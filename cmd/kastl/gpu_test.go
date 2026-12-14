package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/gpu"
	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/state"
)

func TestSetupGPUNeedsRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as root")
	}
	err := setupGPU(gpu.Host{}, gpu.SetupFiles{Etc: t.TempDir()}, "02:00.0", false)
	assert.ErrorContains(t, err, "needs root: sudo kastl gpu setup 02:00.0")
	err = setupGPU(gpu.Host{}, gpu.SetupFiles{Etc: t.TempDir()}, "02:00.0", true)
	assert.ErrorContains(t, err, "needs root: sudo kastl gpu setup --undo 02:00.0")
}

func TestCheckRootExecutable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("files of the test are root-owned")
	}
	path := filepath.Join(t.TempDir(), "kastl")
	require.NoError(t, os.WriteFile(path, nil, 0o755))
	err := checkRootExecutable(path)
	assert.ErrorContains(t, err, fmt.Sprintf("refusing to run %s as root: %s (owner uid %d, mode 0755) can be changed by others than root",
		path, path, os.Getuid()))
	assert.ErrorContains(t, err, "make it root's: 'sudo chown root:root "+path+" && sudo chmod 0755 "+path+"'")

	err = checkRootExecutable(filepath.Join(t.TempDir(), "missing"))
	assert.ErrorContains(t, err, "resolve")
}

// fakeGPU creates an NVIDIA GPU at address in the fake sysfs below sys, bound to driver, alone
// in its IOMMU group; vfio-pci GPUs get a VFIO device node in kastl (accessible).
func fakeGPU(t *testing.T, sys, dev, address, driver string, group int) {
	t.Helper()
	dir := filepath.Join(sys, "bus", "pci", "devices", address)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for name, value := range map[string]string{"vendor": "0x10de", "class": "0x030000", "device": "0x2783"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o644))
	}
	require.NoError(t, os.Symlink("../../../../bus/pci/drivers/"+driver, filepath.Join(dir, "driver")))
	groupDir := filepath.Join(sys, "kernel", "iommu_groups", fmt.Sprint(group))
	require.NoError(t, os.MkdirAll(filepath.Join(groupDir, "devices"), 0o755))
	require.NoError(t, os.Symlink(dir, filepath.Join(groupDir, "devices", address)))
	require.NoError(t, os.Symlink(groupDir, filepath.Join(dir, "iommu_group")))
	if driver == "vfio-pci" {
		node := fmt.Sprintf("vfio%d", group)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "vfio-dev", node), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(dev, "vfio", "devices"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dev, "vfio", "devices", node), nil, 0o600))
	}
}

func TestAssignGPU(t *testing.T) {
	sys, dev := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dev, "iommu"), nil, 0o600))
	fakeGPU(t, sys, dev, "0000:01:00.0", "nvidia", 12)
	fakeGPU(t, sys, dev, "0000:02:00.0", "vfio-pci", 13)
	host := gpu.Host{Sysfs: sys, Dev: dev}
	newWorkspace := func(vm config.VM) *workspace {
		roots := state.Roots{Data: t.TempDir(), Runtime: t.TempDir()}
		return &workspace{ID: "proj", Cfg: &config.Config{VM: vm}, Roots: roots, Paths: roots.Paths("proj")}
	}

	// The first ready GPU, for this start only.
	w := newWorkspace(config.VM{GPU: true})
	require.NoError(t, w.assignGPU(host))
	assert.Equal(t, []string{"0000:02:00.0"}, w.Cfg.VM.GPUs)

	// Pinned in the override, or not needed: left alone.
	w = newWorkspace(config.VM{GPU: true, GPUs: []string{"0000:01:00.0"}})
	require.NoError(t, w.assignGPU(host))
	assert.Equal(t, []string{"0000:01:00.0"}, w.Cfg.VM.GPUs)
	w = newWorkspace(config.VM{})
	require.NoError(t, w.assignGPU(host))
	assert.Empty(t, w.Cfg.VM.GPUs)

	// None ready: every GPU with its reason.
	none := gpu.Host{Sysfs: sys, Dev: t.TempDir()} // /dev/iommu missing
	w = newWorkspace(config.VM{GPU: true})
	err := w.assignGPU(none)
	assert.ErrorContains(t, err, "none is free and ready for passthrough")
	assert.ErrorContains(t, err, "0000:01:00.0: bound to nvidia, not vfio-pci")
	assert.ErrorContains(t, err, "0000:02:00.0: ")
	assert.ErrorContains(t, err, "/iommu: no such file or directory")
	assert.Empty(t, w.Cfg.VM.GPUs)

	// No NVIDIA GPU at all.
	w = newWorkspace(config.VM{GPU: true})
	err = w.assignGPU(gpu.Host{Sysfs: t.TempDir(), Dev: dev})
	assert.ErrorContains(t, err, "this host has no NVIDIA GPU")

	// The GPU lock cannot be taken.
	w = newWorkspace(config.VM{GPU: true})
	w.Roots.Data = filepath.Join(sys, "bus", "pci", "devices", "0000:02:00.0", "vendor", "x")
	err = w.assignGPU(host)
	assert.ErrorContains(t, err, "lock")
}

func TestAssignGPUClaims(t *testing.T) {
	sys, dev := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dev, "iommu"), nil, 0o600))
	fakeGPU(t, sys, dev, "0000:02:00.0", "vfio-pci", 13)
	host := gpu.Host{Sysfs: sys, Dev: dev}
	roots := state.Roots{Data: t.TempDir(), Runtime: t.TempDir()}
	newWorkspace := func(id string, vm config.VM) *workspace {
		return &workspace{ID: id, Cfg: &config.Config{VM: vm}, Roots: roots, Paths: roots.Paths(id)}
	}

	// VM a picks the GPU during its start (VM lock held); its daemon has not started yet.
	a := newWorkspace("a", config.VM{GPU: true})
	lockA, err := a.Paths.LockVM()
	require.NoError(t, err)
	require.NoError(t, a.assignGPU(host))
	assert.Equal(t, []string{"0000:02:00.0"}, a.Cfg.VM.GPUs)

	// A concurrent start of VM b must not get the same GPU, picked or pinned.
	b := newWorkspace("b", config.VM{GPU: true})
	lockB, err := b.Paths.LockVM()
	require.NoError(t, err)
	err = b.assignGPU(host)
	assert.ErrorContains(t, err, "0000:02:00.0: in use by VM a")
	assert.Empty(t, b.Cfg.VM.GPUs)
	pinned := newWorkspace("b", config.VM{GPU: true, GPUs: []string{"0000:02:00.0"}})
	require.NoError(t, pinned.assignGPU(host))
	assert.ErrorContains(t, pinned.checkGPU(host, "0000:02:00.0", 0), "in use by VM a")

	// VM a's start ended (failed here; booted, its daemon spec would name the GPU): the
	// claim is removed.
	a.releaseGPUClaim()
	assert.NoFileExists(t, inventory.GPUClaimFile(a.Paths))
	require.NoError(t, lockA.Release())
	require.NoError(t, b.assignGPU(host))
	assert.Equal(t, []string{"0000:02:00.0"}, b.Cfg.VM.GPUs)
	assert.FileExists(t, inventory.GPUClaimFile(b.Paths))
	require.NoError(t, lockB.Release())

	// A start without a GPU removes an old claim, without the GPU lock: a VM whose spec
	// cannot be read does not matter to it either.
	c := newWorkspace("b", config.VM{})
	c.Roots.Data = filepath.Join(t.TempDir(), "missing", "x") // No GPU lock possible.
	require.NoError(t, c.assignGPU(host))
	assert.NoFileExists(t, inventory.GPUClaimFile(c.Paths))
	// Removing it fails: a directory in its place.
	require.NoError(t, os.Mkdir(inventory.GPUClaimFile(c.Paths), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(inventory.GPUClaimFile(c.Paths), "x"), nil, 0o600))
	assert.ErrorContains(t, c.assignGPU(host), "remove GPU claim")
}

func TestIdleD3Note(t *testing.T) {
	sys := t.TempDir()
	host := gpu.Host{Sysfs: sys}
	assert.Empty(t, idleD3Note(host), "vfio-pci not loaded or built in: unknown")

	parameter := filepath.Join(sys, "module", "vfio_pci", "parameters", "disable_idle_d3")
	require.NoError(t, os.MkdirAll(filepath.Dir(parameter), 0o755))
	require.NoError(t, os.WriteFile(parameter, []byte("Y\n"), 0o644))
	assert.Empty(t, idleD3Note(host), "option active")

	require.NoError(t, os.WriteFile(parameter, []byte("N\n"), 0o644))
	note := idleD3Note(host)
	assert.Contains(t, note, gpu.DisableIdleD3Option)
	assert.Contains(t, note, "initramfs")
}

// setACL adds an entry for the user uid to path as a POSIX access ACL (mode stays 0755), or skips the
// test if the file system does not support ACLs.
func setACL(t *testing.T, path string, uid int) {
	t.Helper()
	const undefinedID = 0xffffffff
	acl := binary.LittleEndian.AppendUint32(nil, 2) // POSIX_ACL_XATTR_VERSION
	for _, entry := range []struct {
		tag, perm uint16
		id        uint32
	}{
		{tag: 0x01, perm: 7, id: undefinedID}, // ACL_USER_OBJ
		{tag: 0x02, perm: 7, id: uint32(uid)}, // ACL_USER
		{tag: 0x04, perm: 5, id: undefinedID}, // ACL_GROUP_OBJ
		{tag: 0x10, perm: 5, id: undefinedID}, // ACL_MASK: keeps the mode 0755
		{tag: 0x20, perm: 5, id: undefinedID}, // ACL_OTHER
	} {
		acl = binary.LittleEndian.AppendUint16(acl, entry.tag)
		acl = binary.LittleEndian.AppendUint16(acl, entry.perm)
		acl = binary.LittleEndian.AppendUint32(acl, entry.id)
	}
	err := unix.Setxattr(path, "system.posix_acl_access", acl, 0)
	if err != nil {
		t.Skipf("set ACL: %v", err)
	}
}

func TestChangeableByOthers(t *testing.T) {
	uid := uint32(os.Getuid())
	path := filepath.Join(t.TempDir(), "kastl")
	require.NoError(t, os.WriteFile(path, nil, 0o644))
	require.NoError(t, os.Chmod(path, 0o755))
	stat := func() unix.Stat_t {
		var stat unix.Stat_t
		require.NoError(t, unix.Stat(path, &stat))
		return stat
	}

	// Owned by "root" (the test user here), not writable by others, no ACL.
	assert.Empty(t, changeableByOthers(path, stat(), uid))
	// Another owner, or writable by the group.
	assert.Contains(t, changeableByOthers(path, stat(), uid+1), "can be changed by others than root")
	require.NoError(t, os.Chmod(path, 0o775))
	assert.Contains(t, changeableByOthers(path, stat(), uid), "mode 0775")
	require.NoError(t, os.Chmod(path, 0o755))

	// An ACL entry is limited by the ACL mask, which the group bits of the mode show: one
	// that grants write access needs a mask with write, which the mode check catches.
	setACL(t, path, int(uid)+1)
	assert.True(t, gpu.HasACL(path))
	assert.Empty(t, changeableByOthers(path, stat(), uid), "the mask r-x limits the rwx entry")
	require.NoError(t, os.Chmod(path, 0o775)) // Sets the mask to rwx.
	assert.Contains(t, changeableByOthers(path, stat(), uid), "mode 0775")
}

func TestUndoSetupFiles(t *testing.T) {
	etc := t.TempDir()
	files := gpu.SetupFiles{Etc: etc}
	modprobe := filepath.Join(etc, "modprobe.d", "kastl-gpu.conf")
	// Only 0000:03:00.0 is still there: an NVIDIA device without modalias (no modprobe call).
	sys := t.TempDir()
	remainingDir := filepath.Join(sys, "bus", "pci", "devices", "0000:03:00.0")
	require.NoError(t, os.MkdirAll(remainingDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(remainingDir, "vendor"), []byte("0x10de\n"), 0o644))
	host := gpu.Host{Sysfs: sys}
	_, err := files.Write([]string{"0000:02:00.0", "0000:02:00.1", "0000:03:00.0"}, []string{"nvidia", "snd_hda_intel"})
	require.NoError(t, err)

	// The GPU is gone: it and the other functions of its slot leave the rule and the
	// modprobe.d hook, the rest stays.
	require.NoError(t, undoSetupFiles(host, files, "0000:02:00.0", "no such device"))
	addresses, err := files.Addresses()
	require.NoError(t, err)
	assert.Equal(t, []string{"0000:03:00.0"}, addresses)
	data, err := os.ReadFile(modprobe)
	require.NoError(t, err)
	assert.Contains(t, string(data), "install kastl_gpu_vfio_override for d in 0000:03:00.0; do ")
	assert.Contains(t, string(data), "softdep nouveau pre: kastl_gpu_vfio_override\n")
	assert.NotContains(t, string(data), "snd_hda_intel", "only the drivers of the remaining device")

	// Not in the rule: nothing changes.
	require.NoError(t, undoSetupFiles(host, files, "0000:05:00.0", "no such device"))
	addresses, err = files.Addresses()
	require.NoError(t, err)
	assert.Equal(t, []string{"0000:03:00.0"}, addresses)

	// The last one: the setup files are removed.
	require.NoError(t, undoSetupFiles(host, files, "0000:03:00.0", "the IOMMU is off"))
	assert.NoFileExists(t, filepath.Join(etc, "udev", "rules.d", "90-kastl-gpu.rules"))
	assert.NoFileExists(t, filepath.Join(etc, "modules-load.d", "kastl-gpu.conf"))
	assert.NoFileExists(t, modprobe)

	// A rule file of someone else is left alone.
	rules := filepath.Join(etc, "udev", "rules.d", "90-kastl-gpu.rules")
	require.NoError(t, os.WriteFile(rules, []byte("# mine\n"), 0o644))
	err = undoSetupFiles(host, files, "0000:03:00.0", "no such device")
	assert.ErrorContains(t, err, "was not written by 'kastl gpu setup'")
}

func TestUndoDrivers(t *testing.T) {
	sys := t.TempDir()
	device := func(address, vendor, modalias string) {
		dir := filepath.Join(sys, "bus", "pci", "devices", address)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "vendor"), []byte(vendor+"\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "modalias"), []byte(modalias+"\n"), 0o644))
	}
	device("0000:03:00.0", "0x10de", "pci:broken")
	device("0000:04:00.0", "0x1002", "pci:amd")
	resolve := func(modalias string) ([]string, error) {
		if modalias == "pci:broken" {
			return nil, errors.New("modprobe failed")
		}
		return []string{"amdgpu"}, nil
	}

	// The device that fails is skipped, also its NVIDIA drivers; the others keep theirs.
	drivers := undoDrivers(gpu.Host{Sysfs: sys}, []string{"0000:03:00.0", "0000:04:00.0"}, resolve)
	assert.Equal(t, []string{"amdgpu"}, drivers)
	assert.Empty(t, undoDrivers(gpu.Host{Sysfs: sys}, nil, resolve))
}

func TestSharedGroupGPUs(t *testing.T) {
	device := gpu.Device{Address: "0000:02:00.0", Group: []gpu.GroupMember{
		{Address: "0000:02:00.1", Class: "0x040300"}, // its audio function
		{Address: "0000:03:00.0", Class: "0x030000"}, // another GPU, set up
		{Address: "0000:04:00.0", Class: "0x030200"}, // another GPU, not set up
		{Address: "0000:00:01.0", Class: "0x060400"}, // bridge
	}}
	configured := []string{"0000:02:00.0", "0000:02:00.1", "0000:03:00.0", "0000:00:01.0"}
	assert.Equal(t, []string{"0000:03:00.0"}, sharedGroupGPUs(device, configured))
	assert.Empty(t, sharedGroupGPUs(gpu.Device{Address: "0000:02:00.0"}, configured))
}
