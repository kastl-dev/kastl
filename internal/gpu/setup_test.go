package gpu

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestSetupFilesWrite(t *testing.T) {
	etc := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(etc, "systemd"), 0o755))
	files := SetupFiles{Etc: etc}
	rules := filepath.Join(etc, "udev", "rules.d", "90-kastl-gpu.rules")
	modules := filepath.Join(etc, "modules-load.d", "kastl-gpu.conf")
	modprobe := filepath.Join(etc, "modprobe.d", "kastl-gpu.conf")
	limits := filepath.Join(etc, "security", "limits.d", "90-kastl-gpu.conf")
	dropIn := filepath.Join(etc, "systemd", "system", "user@.service.d", "90-kastl-gpu.conf")

	addresses, err := files.Addresses()
	require.NoError(t, err)
	assert.Empty(t, addresses, "no rule yet")

	changed, err := files.Write([]string{"0000:02:00.1", "0000:02:00.0", "0000:02:00.0"}, []string{"snd_hda_intel", "nvidia", "nouveau", "nvidia"})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{rules, modules, modprobe, limits, dropIn}, changed)

	data, err := os.ReadFile(rules)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(data), setupHeader))
	assert.Contains(t, string(data), `ACTION=="add", SUBSYSTEM=="pci", KERNEL=="0000:02:00.0", ATTR{driver_override}="vfio-pci"`)
	assert.Contains(t, string(data), `ACTION=="add", SUBSYSTEM=="pci", KERNEL=="0000:02:00.0", DRIVER=="?*", DRIVER!="vfio-pci", `+
		`RUN{builtin}+="kmod load vfio-pci", RUN+="/bin/sh -c 'echo %k > /sys%p/driver/unbind; echo %k > /sys/bus/pci/drivers_probe'"`)
	assert.Contains(t, string(data), `ACTION=="add", SUBSYSTEM=="pci", KERNEL=="0000:02:00.1", DRIVER=="", `+
		`RUN{builtin}+="kmod load vfio-pci", RUN+="/bin/sh -c 'echo %k > /sys/bus/pci/drivers_probe'"`)
	assert.Contains(t, string(data), `ACTION=="add", SUBSYSTEM=="pci", KERNEL=="0000:02:00.1", ATTR{d3cold_allowed}="0"`)
	assert.Contains(t, string(data), `SUBSYSTEM=="vfio-dev", GROUP="kvm", MODE="0660"`)
	assert.Contains(t, string(data), `KERNEL=="iommu", SUBSYSTEM=="misc", GROUP="kvm", MODE="0660"`)
	data, err = os.ReadFile(modprobe)
	require.NoError(t, err)
	assert.Equal(t, setupHeader+"options vfio-pci disable_idle_d3=1\n"+
		"# Set driver_override before a driver that could take a device passed through to kastl VMs loads.\n"+
		"install kastl_gpu_vfio_override for d in 0000:02:00.0 0000:02:00.1; do "+
		"echo vfio-pci > /sys/bus/pci/devices/$d/driver_override; echo 0 > /sys/bus/pci/devices/$d/d3cold_allowed; "+
		"done 2>/dev/null; true\n"+
		"softdep nouveau pre: kastl_gpu_vfio_override\n"+
		"softdep nvidia pre: kastl_gpu_vfio_override\n"+
		"softdep snd_hda_intel pre: kastl_gpu_vfio_override\n", string(data), "drivers sorted, without duplicates")
	data, err = os.ReadFile(limits)
	require.NoError(t, err)
	assert.Contains(t, string(data), "@kvm - memlock unlimited")
	data, err = os.ReadFile(dropIn)
	require.NoError(t, err)
	assert.Contains(t, string(data), "LimitMEMLOCK=infinity")

	addresses, err = files.Addresses()
	require.NoError(t, err)
	assert.Equal(t, []string{"0000:02:00.0", "0000:02:00.1"}, addresses, "sorted, without duplicates")

	// Unchanged content is not written again.
	changed, err = files.Write(addresses, []string{"nouveau", "nvidia", "snd_hda_intel"})
	require.NoError(t, err)
	assert.Empty(t, changed)

	// Other drivers (e.g. setup again after a switch of the host image): only the hook changes.
	changed, err = files.Write(addresses, []string{"nouveau", "nvidia"})
	require.NoError(t, err)
	assert.Equal(t, []string{modprobe}, changed)

	// Without devices everything is removed.
	changed, err = files.Write(nil, nil)
	require.NoError(t, err)
	assert.Len(t, changed, 5)
	for _, path := range []string{rules, modules, modprobe, limits, dropIn} {
		assert.NoFileExists(t, path)
	}
	changed, err = files.Write(nil, nil)
	require.NoError(t, err)
	assert.Empty(t, changed, "nothing left to remove")
}

func TestSetupFilesWithoutSystemd(t *testing.T) {
	etc := t.TempDir()
	changed, err := SetupFiles{Etc: etc}.Write([]string{"0000:02:00.0"}, nil)
	require.NoError(t, err)
	assert.Len(t, changed, 4)
	assert.NoDirExists(t, filepath.Join(etc, "systemd"))
}

func TestSetupFilesForeign(t *testing.T) {
	etc := t.TempDir()
	files := SetupFiles{Etc: etc}
	rules := filepath.Join(etc, "udev", "rules.d", "90-kastl-gpu.rules")
	require.NoError(t, os.MkdirAll(filepath.Dir(rules), 0o755))
	require.NoError(t, os.WriteFile(rules, []byte("# mine\n"), 0o644))

	_, err := files.Addresses()
	assert.ErrorContains(t, err, "was not written by 'kastl gpu setup'")
	_, err = files.Write([]string{"0000:02:00.0"}, nil)
	assert.ErrorContains(t, err, "was not written by 'kastl gpu setup'")
	_, err = files.Write(nil, nil)
	assert.ErrorContains(t, err, "was not written by 'kastl gpu setup'")

	data, err := os.ReadFile(rules)
	require.NoError(t, err)
	assert.Equal(t, "# mine\n", string(data), "left alone")
}

func TestModprobeContent(t *testing.T) {
	const options = "options vfio-pci disable_idle_d3=1\n"
	const comment = "# Set driver_override before a driver that could take a device passed through to kastl VMs loads.\n"
	hook := func(addresses string) string {
		return "install kastl_gpu_vfio_override for d in " + addresses + "; do " +
			"echo vfio-pci > /sys/bus/pci/devices/$d/driver_override; echo 0 > /sys/bus/pci/devices/$d/d3cold_allowed; " +
			"done 2>/dev/null; true\n"
	}
	tests := []struct {
		name      string
		addresses []string
		drivers   []string
		want      string
	}{
		{
			name:      "single device",
			addresses: []string{"0000:01:00.0"},
			drivers:   []string{"nouveau"},
			want:      options + comment + hook("0000:01:00.0") + "softdep nouveau pre: kastl_gpu_vfio_override\n",
		},
		{
			name:      "GPU and audio: every driver gets the hook for all devices",
			addresses: []string{"0000:01:00.0", "0000:01:00.1"},
			drivers:   []string{"nouveau", "nova_core", "nvidia", "snd_hda_intel"},
			want: options + comment + hook("0000:01:00.0 0000:01:00.1") +
				"softdep nouveau pre: kastl_gpu_vfio_override\n" +
				"softdep nova_core pre: kastl_gpu_vfio_override\n" +
				"softdep nvidia pre: kastl_gpu_vfio_override\n" +
				"softdep snd_hda_intel pre: kastl_gpu_vfio_override\n",
		},
		{
			name:      "no driver known: only the options",
			addresses: []string{"0000:01:00.0"},
			want:      options,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, modprobeContent(test.addresses, test.drivers))
		})
	}
}

func TestSetupFilesWriteInvalid(t *testing.T) {
	etc := t.TempDir()
	for _, driver := range []string{"", "nvidia\ninstall evil /bin/sh", "snd-hda-intel", "a b"} {
		_, err := SetupFiles{Etc: etc}.Write([]string{"0000:02:00.0"}, []string{driver})
		assert.ErrorContains(t, err, "invalid module name", "%q", driver)
	}
	for _, address := range []string{"", "02:00.0", "0000:02:00.0; reboot", "0000:02:00.8", "0000:02:20.0", "0000:02:00.0\n"} {
		_, err := SetupFiles{Etc: etc}.Write([]string{address}, nil)
		assert.ErrorContains(t, err, "invalid PCI address", "%q", address)
	}
	assert.NoDirExists(t, filepath.Join(etc, "modprobe.d"), "nothing written")
	assert.NoDirExists(t, filepath.Join(etc, "udev"), "nothing written")

	// Module names with capitals exist (BusLogic).
	_, err := SetupFiles{Etc: etc}.Write([]string{"0000:02:00.0"}, []string{"BusLogic"})
	require.NoError(t, err)
}

func TestHostDrivers(t *testing.T) {
	sys := fakeSysfs(t,
		fakePCIDevice{address: "0000:01:00.0", vendor: nvidiaVendor, class: "0x030000", group: 13},
		fakePCIDevice{address: "0000:01:00.1", vendor: nvidiaVendor, class: "0x040300", group: 13},
		fakePCIDevice{address: "0000:02:00.0", vendor: "0x1002", class: "0x030000", group: 14},
		fakePCIDevice{address: "0000:03:00.0", vendor: "0x8086", class: "0x020000", group: 15},
	)
	devices := filepath.Join(sys, "bus", "pci", "devices")
	modaliases := map[string]string{
		"0000:01:00.0": "pci:v000010DEd00002B85sv00001462sd0000531Cbc03sc00i00",
		"0000:01:00.1": "pci:v000010DEd000022E8sv00001462sd0000531Cbc04sc03i00",
		"0000:02:00.0": "pci:v00001002d0000744Csv00001DA2sd0000E471bc03sc00i00",
	}
	for address, modalias := range modaliases {
		require.NoError(t, os.WriteFile(filepath.Join(devices, address, "modalias"), []byte(modalias+"\n"), 0o644))
	}
	resolved := map[string][]string{
		modaliases["0000:01:00.0"]: {"nouveau"}, // nvidia not installed (non-CUDA image)
		modaliases["0000:01:00.1"]: {"snd-hda-intel"},
		modaliases["0000:02:00.0"]: {"amdgpu"},
	}
	var calls []string
	resolve := func(modalias string) ([]string, error) {
		calls = append(calls, modalias)
		return resolved[modalias], nil
	}
	host := Host{Sysfs: sys}

	drivers, err := host.Drivers([]string{"0000:01:00.0", "0000:01:00.1"}, resolve)
	require.NoError(t, err)
	assert.Equal(t, []string{"nouveau", "nova_core", "nvidia", "snd_hda_intel"}, drivers,
		"NVIDIA drivers always, dashes replaced, sorted, without duplicates")

	drivers, err = host.Drivers([]string{"0000:02:00.0"}, resolve)
	require.NoError(t, err)
	assert.Equal(t, []string{"amdgpu"}, drivers, "no NVIDIA drivers for other vendors")

	// Gone, or without a modalias (no lookup): skipped.
	calls = nil
	drivers, err = host.Drivers([]string{"0000:09:00.0", "0000:03:00.0"}, resolve)
	require.NoError(t, err)
	assert.Empty(t, drivers)
	assert.Empty(t, calls)

	_, err = host.Drivers([]string{"0000:02:00.0"}, func(string) ([]string, error) {
		return nil, errors.New("modprobe failed")
	})
	assert.ErrorContains(t, err, "modprobe failed")

	_, err = host.Drivers([]string{"0000:02:00.0"}, func(string) ([]string, error) {
		return []string{"amdgpu;reboot"}, nil
	})
	assert.ErrorContains(t, err, `invalid module name "amdgpu;reboot"`)
}

func TestBindDevices(t *testing.T) {
	device := Device{
		Address: "0000:02:00.0",
		Group: []GroupMember{
			{Address: "0000:00:01.0", Class: "0x060400", Driver: "pcieport"},
			{Address: "0000:02:00.1", Class: "0x040300", Driver: "snd_hda_intel"},
		},
	}
	assert.Equal(t, []string{"0000:02:00.0", "0000:02:00.1"}, BindDevices(device))
}

// nullNumber returns the device number of /dev/null as sysfs writes it.
func nullNumber(t *testing.T) string {
	t.Helper()
	var stat unix.Stat_t
	require.NoError(t, unix.Stat("/dev/null", &stat))
	return strconv.FormatUint(uint64(unix.Major(stat.Rdev)), 10) + ":" + strconv.FormatUint(uint64(unix.Minor(stat.Rdev)), 10)
}

func TestHostUsers(t *testing.T) {
	sys := fakeSysfs(t,
		fakePCIDevice{address: "0000:02:00.0", vendor: nvidiaVendor, class: "0x030000", device: "0x2783", driver: "nvidia", group: 13},
		fakePCIDevice{address: "0000:02:00.1", vendor: nvidiaVendor, class: "0x040300", device: "0x22bc", driver: "snd_hda_intel", group: 13},
	)
	gpuDir := filepath.Join(sys, "bus", "pci", "devices", "0000:02:00.0")
	audioDir := filepath.Join(sys, "bus", "pci", "devices", "0000:02:00.1")
	write := func(path, content string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content+"\n"), 0o644))
	}
	// A connected and a disconnected display; a sound node with an unrelated number.
	write(filepath.Join(gpuDir, "drm", "card1", "card1-DP-1", "status"), "connected")
	write(filepath.Join(gpuDir, "drm", "card1", "card1-HDMI-A-1", "status"), "disconnected")
	write(filepath.Join(audioDir, "sound", "card2", "controlC2", "dev"), "116:2")
	// The render node is /dev/null, which a fake process holds open.
	write(filepath.Join(gpuDir, "drm", "renderD129", "dev"), nullNumber(t))

	proc := t.TempDir()
	write(filepath.Join(proc, "4711", "comm"), "python3")
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "4711", "fd"), 0o755))
	require.NoError(t, os.Symlink("/dev/null", filepath.Join(proc, "4711", "fd", "3")))
	write(filepath.Join(proc, "4712", "comm"), "bash")
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "4712", "fd"), 0o755))
	require.NoError(t, os.Symlink("/dev/zero", filepath.Join(proc, "4712", "fd", "0")))
	write(filepath.Join(proc, "self", "comm"), "ignored")
	write(filepath.Join(proc, "4713", "comm"), "kernel thread without fd")

	users, err := Host{Sysfs: sys, Proc: proc}.Users([]string{"0000:02:00.0", "0000:02:00.1"})
	require.NoError(t, err)
	assert.Equal(t, []string{"monitor on card1-DP-1", "python3 (PID 4711)"}, users)

	users, err = Host{Sysfs: sys, Proc: proc}.Users([]string{"0000:02:00.1"})
	require.NoError(t, err)
	assert.Empty(t, users, "nobody holds the sound node")

	_, err = Host{Sysfs: sys, Proc: filepath.Join(proc, "missing")}.Users([]string{"0000:02:00.0"})
	assert.ErrorContains(t, err, "list processes")
}

func TestHostNvidiaMinor(t *testing.T) {
	proc := t.TempDir()
	dir := filepath.Join(proc, "driver", "nvidia", "gpus", "0000:02:00.0")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "information"),
		[]byte("Model: \t\t NVIDIA GeForce RTX 4070 SUPER\nIRQ:   \t\t 180\nDevice Minor: \t 1\n"), 0o644))

	minor, ok := Host{Proc: proc}.nvidiaMinor("0000:02:00.0")
	assert.True(t, ok)
	assert.Equal(t, uint32(1), minor)
	_, ok = Host{Proc: proc}.nvidiaMinor("0000:01:00.0")
	assert.False(t, ok)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "information"), []byte("Device Minor: x\n"), 0o644))
	_, ok = Host{Proc: proc}.nvidiaMinor("0000:02:00.0")
	assert.False(t, ok)
}

func TestParseDeviceNumber(t *testing.T) {
	number, ok := parseDeviceNumber("226:129")
	assert.True(t, ok)
	assert.Equal(t, unix.Mkdev(226, 129), number)
	for _, invalid := range []string{"", "226", "x:1", "1:x"} {
		_, ok = parseDeviceNumber(invalid)
		assert.False(t, ok, invalid)
	}
}

func TestHostRebind(t *testing.T) {
	sys := fakeSysfs(t,
		fakePCIDevice{address: "0000:02:00.0", vendor: nvidiaVendor, class: "0x030000", driver: "nvidia", group: 13},
		fakePCIDevice{address: "0000:02:00.1", vendor: nvidiaVendor, class: "0x040300", group: 13},
		fakePCIDevice{address: "0000:03:00.0", vendor: nvidiaVendor, class: "0x030000", driver: "vfio-pci", group: 14},
	)
	devices := filepath.Join(sys, "bus", "pci", "devices")
	attributes := func(address string) (string, string) {
		dir := filepath.Join(devices, address)
		override := filepath.Join(dir, "driver_override")
		require.NoError(t, os.WriteFile(override, nil, 0o644))
		target, err := os.Readlink(filepath.Join(dir, "driver"))
		if err != nil {
			return override, ""
		}
		unbind := filepath.Join(dir, target, "unbind")
		require.NoError(t, os.MkdirAll(filepath.Dir(unbind), 0o755))
		require.NoError(t, os.WriteFile(unbind, nil, 0o644))
		return override, unbind
	}
	probe := filepath.Join(sys, "bus", "pci", "drivers_probe")
	require.NoError(t, os.WriteFile(probe, nil, 0o644))
	read := func(path string) string {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(data)
	}
	host := Host{Sysfs: sys}
	d3cold := func(address string) string {
		path := filepath.Join(devices, address, "d3cold_allowed")
		require.NoError(t, os.WriteFile(path, nil, 0o644))
		return path
	}

	// Bound to nvidia: override, D3cold off, unbind; the fake driver link stays, so no probe.
	override, unbind := attributes("0000:02:00.0")
	d3coldAllowed := d3cold("0000:02:00.0")
	require.NoError(t, host.Rebind("0000:02:00.0", true))
	assert.Equal(t, "vfio-pci", read(override))
	assert.Equal(t, "0", read(d3coldAllowed))
	assert.Equal(t, "0000:02:00.0", read(unbind))
	assert.Empty(t, read(probe))

	// Without a driver (and without d3cold_allowed: no power management): override and probe.
	override, _ = attributes("0000:02:00.1")
	require.NoError(t, host.Rebind("0000:02:00.1", true))
	assert.Equal(t, "vfio-pci", read(override))
	assert.Equal(t, "0000:02:00.1", read(probe))

	// Already at vfio-pci: only the override.
	override, unbind = attributes("0000:03:00.0")
	require.NoError(t, host.Rebind("0000:03:00.0", true))
	assert.Equal(t, "vfio-pci", read(override))
	assert.Empty(t, read(unbind))

	// Back: the override is cleared and vfio-pci unbound.
	override, unbind = attributes("0000:03:00.0") // sysfs attributes are not appended to
	d3coldAllowed = d3cold("0000:03:00.0")
	require.NoError(t, host.Rebind("0000:03:00.0", false))
	assert.Equal(t, "1", read(d3coldAllowed), "D3cold allowed again")
	assert.Equal(t, "\n", read(override))
	assert.Equal(t, "0000:03:00.0", read(unbind))

	// A device without the attributes.
	err := host.Rebind("0000:09:00.0", true)
	assert.ErrorContains(t, err, "driver_override")
}

func TestHostGrantAccess(t *testing.T) {
	dev := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dev, "vfio", "devices"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dev, "iommu"), nil, 0o600))
	vfio := filepath.Join(dev, "vfio", "devices", "vfio0")
	require.NoError(t, os.WriteFile(vfio, nil, 0o600))

	// The own group: chown works without root.
	gid := os.Getgid()
	if os.Geteuid() != 0 {
		// Only root may chown to owner 0; as non-root the error path is tested.
		err := Host{Dev: dev}.GrantAccess(Device{VFIODevice: vfio}, gid)
		assert.ErrorContains(t, err, "chown")
		return
	}
	require.NoError(t, Host{Dev: dev}.GrantAccess(Device{VFIODevice: vfio}, gid))
	for _, path := range []string{filepath.Join(dev, "iommu"), vfio} {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o660), info.Mode().Perm())
	}
}

func TestHostRebindAllRollback(t *testing.T) {
	sys := fakeSysfs(t,
		fakePCIDevice{address: "0000:02:00.0", vendor: nvidiaVendor, class: "0x030000", group: 13},
		fakePCIDevice{address: "0000:02:00.1", vendor: nvidiaVendor, class: "0x040300", group: 13},
	)
	devices := filepath.Join(sys, "bus", "pci", "devices")
	override := filepath.Join(devices, "0000:02:00.0", "driver_override")
	require.NoError(t, os.WriteFile(override, nil, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(sys, "bus", "pci", "drivers_probe"), nil, 0o644))
	host := Host{Sysfs: sys}

	// The audio function has no driver_override: binding fails there and the GPU is
	// given back (its override cleared again). The audio function was not changed.
	err := host.RebindAll([]string{"0000:02:00.0", "0000:02:00.1"}, true)
	require.Error(t, err)
	assert.ErrorContains(t, err, "0000:02:00.1/driver_override")
	assert.NotContains(t, err.Error(), "give", "nothing to give back")
	data, err := os.ReadFile(override)
	require.NoError(t, err)
	assert.Equal(t, "\nfio-pci", string(data), "\\n written over vfio-pci (sysfs would clear it)")

	// Giving back does not roll anything back.
	err = host.RebindAll([]string{"0000:02:00.1"}, false)
	assert.ErrorContains(t, err, "driver_override")
	assert.NotContains(t, err.Error(), "give")

	require.NoError(t, host.RebindAll([]string{"0000:02:00.0"}, true))
}

func TestHostBindAllThenRollsBack(t *testing.T) {
	sys := fakeSysfs(t,
		fakePCIDevice{address: "0000:02:00.0", vendor: nvidiaVendor, class: "0x030000", group: 13},
		fakePCIDevice{address: "0000:02:00.1", vendor: nvidiaVendor, class: "0x040300", group: 13},
	)
	devices := filepath.Join(sys, "bus", "pci", "devices")
	addresses := []string{"0000:02:00.0", "0000:02:00.1"}
	for _, address := range addresses {
		require.NoError(t, os.WriteFile(filepath.Join(devices, address, "driver_override"), nil, 0o644))
	}
	require.NoError(t, os.WriteFile(filepath.Join(sys, "bus", "pci", "drivers_probe"), nil, 0o644))
	host := Host{Sysfs: sys}
	overrides := func() []string {
		var values []string
		for _, address := range addresses {
			values = append(values, host.readBinding(address).override)
		}
		return values
	}

	// Writing the boot configuration fails after the binding: the devices are given back.
	bound := false
	err := host.BindAllThen(addresses, func() error {
		bound = slices.Equal(overrides(), []string{vfioDriver, vfioDriver})
		return errors.New("write /etc/udev/rules.d: read-only file system")
	})
	require.ErrorContains(t, err, "read-only file system")
	assert.NotContains(t, err.Error(), "give", "the rollback worked")
	assert.True(t, bound, "configure runs with the devices bound")
	assert.NotContains(t, overrides(), vfioDriver, "no device stays at vfio-pci")

	// A binding that fails does not run configure.
	require.NoError(t, os.Remove(filepath.Join(devices, "0000:02:00.1", "driver_override")))
	err = host.BindAllThen(addresses, func() error {
		t.Error("configure must not run")
		return nil
	})
	require.Error(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(devices, "0000:02:00.1", "driver_override"), nil, 0o644))

	// Success keeps the binding.
	require.NoError(t, host.BindAllThen(addresses, func() error { return nil }))
	assert.Equal(t, []string{vfioDriver, vfioDriver}, overrides())
}

func TestHostRebindAllRollbackKeepsPreviousBindings(t *testing.T) {
	sys := fakeSysfs(t,
		fakePCIDevice{address: "0000:02:00.0", vendor: nvidiaVendor, class: "0x030000", driver: "vfio-pci", group: 13},
		fakePCIDevice{address: "0000:02:00.1", vendor: nvidiaVendor, class: "0x030000", driver: "nvidia", group: 13},
		fakePCIDevice{address: "0000:02:00.2", vendor: nvidiaVendor, class: "0x040300", group: 13},
	)
	devices := filepath.Join(sys, "bus", "pci", "devices")
	write := func(path, content string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	read := func(path string) string {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(data)
	}
	unbind := func(address string) string {
		target, err := os.Readlink(filepath.Join(devices, address, "driver"))
		require.NoError(t, err)
		return filepath.Join(devices, address, target, "unbind")
	}
	// 02:00.0 is at vfio-pci already (set up for another GPU of the group).
	write(filepath.Join(devices, "0000:02:00.0", "driver_override"), "vfio-pci\n")
	write(filepath.Join(devices, "0000:02:00.0", "d3cold_allowed"), "0\n")
	write(unbind("0000:02:00.0"), "")
	// 02:00.1 is at nvidia without override.
	write(filepath.Join(devices, "0000:02:00.1", "driver_override"), "(null)\n")
	write(filepath.Join(devices, "0000:02:00.1", "d3cold_allowed"), "1\n")
	write(unbind("0000:02:00.1"), "")
	write(filepath.Join(sys, "bus", "pci", "drivers_probe"), "")
	host := Host{Sysfs: sys}

	// 02:00.2 lacks driver_override: binding fails; only 02:00.1 is put back.
	err := host.RebindAll([]string{"0000:02:00.0", "0000:02:00.1", "0000:02:00.2"}, true)
	require.Error(t, err)
	assert.ErrorContains(t, err, "0000:02:00.2/driver_override")
	assert.NotContains(t, err.Error(), "give")

	assert.Equal(t, "vfio-pci\n", read(filepath.Join(devices, "0000:02:00.0", "driver_override")), "unchanged")
	assert.Equal(t, "0\n", read(filepath.Join(devices, "0000:02:00.0", "d3cold_allowed")), "unchanged")
	assert.Empty(t, read(unbind("0000:02:00.0")), "vfio-pci not unbound")

	// Bound to vfio-pci by this call: override cleared, D3cold restored; the fake driver link
	// still names nvidia, so the restore neither unbinds nor probes.
	assert.Equal(t, "\n", read(filepath.Join(devices, "0000:02:00.1", "driver_override"))[:1])
	assert.Equal(t, "1\n", read(filepath.Join(devices, "0000:02:00.1", "d3cold_allowed")))
	assert.Equal(t, "0000:02:00.1", read(unbind("0000:02:00.1")), "unbound once by Rebind")
	assert.Empty(t, read(filepath.Join(sys, "bus", "pci", "drivers_probe")))
}

func TestHostRestore(t *testing.T) {
	sys := fakeSysfs(t, fakePCIDevice{address: "0000:02:00.0", vendor: nvidiaVendor, class: "0x030000", driver: "vfio-pci", group: 13})
	dir := filepath.Join(sys, "bus", "pci", "devices", "0000:02:00.0")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "driver_override"), []byte("vfio-pci"), 0o644))
	target, err := os.Readlink(filepath.Join(dir, "driver"))
	require.NoError(t, err)
	unbind := filepath.Join(dir, target, "unbind")
	require.NoError(t, os.MkdirAll(filepath.Dir(unbind), 0o755))
	require.NoError(t, os.WriteFile(unbind, nil, 0o644))
	host := Host{Sysfs: sys}

	// Was at nvidia: vfio-pci is unbound (the fake driver link stays, so no probe).
	require.NoError(t, host.restore("0000:02:00.0", binding{driver: "nvidia"}))
	data, err := os.ReadFile(unbind)
	require.NoError(t, err)
	assert.Equal(t, "0000:02:00.0", string(data))

	// Unchanged: nothing is written.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "driver_override"), []byte("vfio-pci"), 0o644))
	require.NoError(t, host.restore("0000:02:00.0", host.readBinding("0000:02:00.0")))

	// The override cannot be written.
	require.NoError(t, os.Remove(filepath.Join(dir, "driver_override")))
	err = host.restore("0000:02:00.0", binding{driver: "vfio-pci", override: "nvidia"})
	assert.ErrorContains(t, err, "driver_override")
}
