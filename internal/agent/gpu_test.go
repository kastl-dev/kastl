package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/seed"
)

// nvidiaInformation is a /proc/driver/nvidia/gpus/<bdf>/information file of a real driver.
const nvidiaInformation = `Model: 		 NVIDIA GeForce RTX 4090
IRQ:   		 42
GPU UUID: 	 GPU-01234567-89ab-cdef-0123-456789abcdef
Video BIOS: 	 95.02.18.80.5f
Bus Type: 	 PCIe
DMA Size: 	 47 bits
DMA Mask: 	 0x7fffffffffff
Bus Location: 	 0000:01:00.0
Device Minor: 	 %s
GPU Excluded:	 No
`

// procDevices is a /proc/devices file with nvidia-uvm as character device.
const procDevices = `Character devices:
  1 mem
  4 /dev/vc/0
  5 /dev/tty
195 nvidia
195 nvidiactl
234 nvidia-uvm
254 rtc

Block devices:
  7 loop
252 nvidia-block
254 virtblk
`

// information returns nvidiaInformation with the device minor.
func information(minor string) string {
	return strings.Replace(nvidiaInformation, "%s", minor, 1)
}

func TestParseDeviceMinor(t *testing.T) {
	tests := []struct {
		name    string
		info    string
		want    int
		wantErr string
	}{
		{name: "minor 0", info: information("0"), want: 0},
		{name: "minor 3", info: information("3"), want: 3},
		{name: "highest GPU minor", info: information("253"), want: 253},
		{name: "nvidia-modeset minor", info: information("254"), wantErr: `invalid device minor "254"`},
		{name: "missing line", info: "Model: \t NVIDIA\nIRQ: 42\n", wantErr: "no device minor"},
		{name: "empty", info: "", wantErr: "no device minor"},
		{name: "not a number", info: information("zero"), wantErr: `invalid device minor "zero"`},
		{name: "nvidiactl minor", info: information("255"), wantErr: `invalid device minor "255"`},
		{name: "negative", info: information("-1"), wantErr: `invalid device minor "-1"`},
		{name: "empty value", info: information(""), wantErr: "invalid device minor"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseDeviceMinor(tt.info)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseCharMajor(t *testing.T) {
	tests := []struct {
		name    string
		devices string
		device  string
		want    uint32
		wantErr string
	}{
		{name: "nvidia-uvm", devices: procDevices, device: "nvidia-uvm", want: 234},
		{name: "nvidia", devices: procDevices, device: "nvidia", want: 195},
		{name: "only a block device", devices: procDevices, device: "nvidia-block", wantErr: "no character device nvidia-block registered"},
		{name: "only a block device named like it", devices: procDevices, device: "virtblk", wantErr: "no character device virtblk"},
		{name: "missing", devices: procDevices, device: "nvidia-modeset", wantErr: "no character device nvidia-modeset"},
		{name: "before any section", devices: "234 nvidia-uvm\nCharacter devices:\n  1 mem\n", device: "nvidia-uvm", wantErr: "no character device"},
		{name: "invalid number", devices: "Character devices:\nabc nvidia-uvm\n", device: "nvidia-uvm", wantErr: `invalid major of nvidia-uvm: "abc"`},
		{name: "number too large", devices: "Character devices:\n99999999999 nvidia-uvm\n", device: "nvidia-uvm", wantErr: "invalid major"},
		{name: "empty", devices: "", device: "nvidia-uvm", wantErr: "no character device"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseCharMajor(tt.devices, tt.device)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// fakeProc builds a /proc tree with the given GPU information files (by PCI address) and
// /proc/devices content (none if empty).
func fakeProc(t *testing.T, gpus map[string]string, devices string) string {
	t.Helper()
	proc := t.TempDir()
	if gpus != nil {
		gpusDir := filepath.Join(proc, "driver", "nvidia", "gpus")
		require.NoError(t, os.MkdirAll(gpusDir, 0o755))
		for address, info := range gpus {
			require.NoError(t, os.MkdirAll(filepath.Join(gpusDir, address), 0o755))
			if info != "" {
				require.NoError(t, os.WriteFile(filepath.Join(gpusDir, address, "information"), []byte(info), 0o644))
			}
		}
	}
	if devices != "" {
		require.NoError(t, os.WriteFile(filepath.Join(proc, "devices"), []byte(devices), 0o644))
	}
	return proc
}

func TestCreateNvidiaDevicesErrors(t *testing.T) {
	tests := []struct {
		name    string
		gpus    map[string]string
		devices string
		wantErr string
	}{
		{name: "driver not loaded", gpus: nil, devices: procDevices, wantErr: "list GPUs of the driver"},
		{name: "no GPU", gpus: map[string]string{}, devices: procDevices, wantErr: "the driver found no GPU"},
		{name: "missing information", gpus: map[string]string{"0000:01:00.0": ""}, devices: procDevices, wantErr: "read GPU 0000:01:00.0"},
		{name: "invalid information", gpus: map[string]string{"0000:01:00.0": "Device Minor: x\n"}, devices: procDevices, wantErr: `GPU 0000:01:00.0: invalid device minor "x"`},
		{name: "no /proc/devices", gpus: map[string]string{"0000:01:00.0": information("0")}, wantErr: "devices"},
		{name: "nvidia-uvm missing", gpus: map[string]string{"0000:01:00.0": information("0")}, devices: "Character devices:\n195 nvidia\n", wantErr: "no character device nvidia-uvm"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proc := fakeProc(t, tt.gpus, tt.devices)
			dev := t.TempDir()
			_, err := createNvidiaDevices(proc, dev, true)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			entries, err := os.ReadDir(dev)
			require.NoError(t, err)
			assert.Empty(t, entries, "no node is created before all were found")
		})
	}
}

func TestCreateNvidiaDevices(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mknod needs root")
	}
	for _, graphics := range []bool{true, false} {
		t.Run(fmt.Sprintf("graphics %t", graphics), func(t *testing.T) {
			proc := fakeProc(t, map[string]string{
				"0000:01:00.0": information("0"),
				"0000:02:00.0": information("1"),
			}, procDevices)
			dev := t.TempDir()
			// A stale file is replaced.
			require.NoError(t, os.WriteFile(filepath.Join(dev, "nvidia0"), nil, 0o600))

			minors, err := createNvidiaDevices(proc, dev, graphics)
			require.NoError(t, err)
			assert.Equal(t, []int{0, 1}, minors)

			want := map[string]uint64{
				"nvidiactl":        unix.Mkdev(195, 255),
				"nvidia0":          unix.Mkdev(195, 0),
				"nvidia1":          unix.Mkdev(195, 1),
				"nvidia-uvm":       unix.Mkdev(234, 0),
				"nvidia-uvm-tools": unix.Mkdev(234, 1),
			}
			if graphics {
				want["nvidia-modeset"] = unix.Mkdev(195, 254)
			} else {
				assert.NoFileExists(t, filepath.Join(dev, "nvidia-modeset"))
			}
			for name, number := range want {
				var st unix.Stat_t
				err = unix.Lstat(filepath.Join(dev, name), &st)
				require.NoError(t, err, name)
				assert.Equal(t, uint32(unix.S_IFCHR), st.Mode&unix.S_IFMT, name)
				assert.Equal(t, uint32(0o666), st.Mode&0o777, name)
				assert.Equal(t, number, st.Rdev, name)
			}
		})
	}
}

func TestLockModules(t *testing.T) {
	t.Run("writes 1", func(t *testing.T) {
		procSys := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(procSys, "kernel"), 0o755))
		err := lockModules(procSys)
		require.NoError(t, err)
		data, err := os.ReadFile(filepath.Join(procSys, "kernel", "modules_disabled"))
		require.NoError(t, err)
		assert.Equal(t, "1\n", string(data))
	})
	t.Run("kernel without module support", func(t *testing.T) {
		err := lockModules(t.TempDir())
		assert.NoError(t, err)
	})
	t.Run("write fails", func(t *testing.T) {
		procSys := t.TempDir()
		// A directory where the file should be.
		require.NoError(t, os.MkdirAll(filepath.Join(procSys, "kernel", "modules_disabled"), 0o755))
		err := lockModules(procSys)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "lock module loading")
	})
}

func TestReplaceSymlink(t *testing.T) {
	t.Run("creates", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "nvidia-smi")
		err := replaceSymlink("/run/kastl/gpu/bin/nvidia-smi", link)
		require.NoError(t, err)
		target, err := os.Readlink(link)
		require.NoError(t, err)
		assert.Equal(t, "/run/kastl/gpu/bin/nvidia-smi", target)
	})
	t.Run("replaces a symlink", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "nvidia-smi")
		require.NoError(t, os.Symlink("/old", link))
		err := replaceSymlink("/new", link)
		require.NoError(t, err)
		target, err := os.Readlink(link)
		require.NoError(t, err)
		assert.Equal(t, "/new", target)
	})
	t.Run("refuses a regular file", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "nvidia-smi")
		require.NoError(t, os.WriteFile(link, []byte("mine"), 0o755))
		err := replaceSymlink("/new", link)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exists and is not a symlink")
		data, err := os.ReadFile(link)
		require.NoError(t, err)
		assert.Equal(t, "mine", string(data), "the file is left alone")
	})
	t.Run("missing parent", func(t *testing.T) {
		err := replaceSymlink("/new", filepath.Join(t.TempDir(), "missing", "nvidia-smi"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "create")
	})
}

func TestModuleLoadError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		hint string
	}{
		{name: "no device", err: unix.ENODEV, hint: "the driver took no NVIDIA GPU"},
		{name: "key rejected", err: unix.EKEYREJECTED, hint: "another kastl build"},
		{name: "no key", err: unix.ENOKEY, hint: "another kastl build"},
		{name: "locked", err: unix.EPERM, hint: "module loading is locked"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := moduleLoadError(tt.err)
			assert.Contains(t, got.Error(), tt.hint)
			assert.Contains(t, got.Error(), tt.err.Error())
			assert.ErrorIs(t, got, tt.err)
		})
	}

	t.Run("other errors pass through", func(t *testing.T) {
		other := errors.New("boom")
		assert.Same(t, other, moduleLoadError(other))
		assert.Equal(t, unix.EINVAL, moduleLoadError(unix.EINVAL))
	})
}

func TestNvidiaCDISpec(t *testing.T) {
	t.Run("CUDA only", func(t *testing.T) {
		data, err := nvidiaCDISpec([]int{0, 1}, false)
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"cdiVersion": "0.5.0",
			"kind": "nvidia.com/gpu",
			"devices": [
				{"name": "0", "containerEdits": {"deviceNodes": [{"path": "/dev/nvidia0"}]}},
				{"name": "1", "containerEdits": {"deviceNodes": [{"path": "/dev/nvidia1"}]}},
				{"name": "all", "containerEdits": {"deviceNodes": [{"path": "/dev/nvidia0"}, {"path": "/dev/nvidia1"}]}}
			],
			"containerEdits": {
				"deviceNodes": [{"path": "/dev/nvidiactl"}, {"path": "/dev/nvidia-uvm"}, {"path": "/dev/nvidia-uvm-tools"}],
				"mounts": [{"hostPath": "/usr/local/nvidia", "containerPath": "/usr/local/nvidia", "options": ["ro", "nosuid", "nodev", "bind"]}]
			}
		}`, string(data))
	})
	t.Run("graphics", func(t *testing.T) {
		data, err := nvidiaCDISpec([]int{0}, true)
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"cdiVersion": "0.5.0",
			"kind": "nvidia.com/gpu",
			"devices": [
				{"name": "0", "containerEdits": {"deviceNodes": [{"path": "/dev/nvidia0"}]}},
				{"name": "all", "containerEdits": {"deviceNodes": [{"path": "/dev/nvidia0"}]}}
			],
			"containerEdits": {
				"deviceNodes": [{"path": "/dev/nvidiactl"}, {"path": "/dev/nvidia-uvm"}, {"path": "/dev/nvidia-uvm-tools"}, {"path": "/dev/nvidia-modeset"}],
				"mounts": [
					{"hostPath": "/usr/local/nvidia", "containerPath": "/usr/local/nvidia", "options": ["ro", "nosuid", "nodev", "bind"]},
					{"hostPath": "/usr/local/nvidia/share/vulkan/icd.d/nvidia_icd.json", "containerPath": "/etc/vulkan/icd.d/kastl-nvidia.json", "options": ["ro", "nosuid", "nodev", "bind"]},
					{"hostPath": "/usr/local/nvidia/share/glvnd/egl_vendor.d/10_nvidia.json", "containerPath": "/etc/glvnd/egl_vendor.d/10_kastl-nvidia.json", "options": ["ro", "nosuid", "nodev", "bind"]}
				]
			}
		}`, string(data))
	})
}

// fakeBundle creates the files of the GPU bundle that nvidiaLinks point to below root.
func fakeBundle(t *testing.T, root string) {
	t.Helper()
	for _, l := range nvidiaLinks() {
		writeTestFile(t, filepath.Join(root, l.Target), "x")
	}
}

func TestLinkNvidiaFiles(t *testing.T) {
	t.Run("creates and replaces", func(t *testing.T) {
		root := t.TempDir()
		fakeBundle(t, root)
		// A symlink of an earlier boot is replaced.
		old := filepath.Join(root, nvidiaVulkanICDLink)
		require.NoError(t, os.MkdirAll(filepath.Dir(old), 0o755))
		require.NoError(t, os.Symlink("/old", old))

		warnings := linkNvidiaFiles(root, true)
		assert.Empty(t, warnings)
		for _, l := range nvidiaLinks() {
			target, err := os.Readlink(filepath.Join(root, l.Link))
			require.NoError(t, err, l.Link)
			assert.Equal(t, l.Target, target, "absolute target in the bundle")
		}
	})
	t.Run("missing in the bundle", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, filepath.Join(root, seed.GPUMountPoint, "bin", "nvidia-smi"), "x")

		warnings := linkNvidiaFiles(root, true)
		require.Len(t, warnings, 2)
		assert.Contains(t, warnings[0], "link "+nvidiaVulkanICDLink+": not in the GPU bundle")
		assert.Contains(t, warnings[1], "link "+nvidiaEGLVendorLink+": not in the GPU bundle")
		assert.NoFileExists(t, filepath.Join(root, nvidiaVulkanICDLink))
		_, err := os.Readlink(filepath.Join(root, nvidiaSMILink))
		assert.NoError(t, err, "the others are linked")
	})
	t.Run("leaves the image's own file", func(t *testing.T) {
		root := t.TempDir()
		fakeBundle(t, root)
		own := filepath.Join(root, nvidiaEGLVendorLink)
		writeTestFile(t, own, "mine")

		warnings := linkNvidiaFiles(root, true)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "exists and is not a symlink")
		data, err := os.ReadFile(own)
		require.NoError(t, err)
		assert.Equal(t, "mine", string(data))
	})
	t.Run("without graphics", func(t *testing.T) {
		root := t.TempDir()
		fakeBundle(t, root)
		// The Vulkan ICD of an earlier boot with graphics goes, the image's own EGL file stays.
		icd := filepath.Join(root, nvidiaVulkanICDLink)
		require.NoError(t, os.MkdirAll(filepath.Dir(icd), 0o755))
		require.NoError(t, os.Symlink(filepath.Join(seed.GPUMountPoint, "share", "vulkan", "icd.d", "nvidia_icd.json"), icd))
		own := filepath.Join(root, nvidiaEGLVendorLink)
		writeTestFile(t, own, "mine")

		warnings := linkNvidiaFiles(root, false)
		assert.Empty(t, warnings)
		_, err := os.Readlink(filepath.Join(root, nvidiaSMILink))
		assert.NoError(t, err, "nvidia-smi is linked")
		_, err = os.Lstat(icd)
		assert.ErrorIs(t, err, os.ErrNotExist, "no loader points at a driver without graphics")
		assert.FileExists(t, own)
	})
}

func TestWriteNvidiaCDISpec(t *testing.T) {
	path := filepath.Join(t.TempDir(), "var", "run", "cdi", "kastl-nvidia.json")
	require.NoError(t, writeNvidiaCDISpec(path, []int{0}, true))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"kind": "nvidia.com/gpu"`)

	// A file where the directory should be.
	blocked := filepath.Join(t.TempDir(), "cdi")
	require.NoError(t, os.WriteFile(blocked, nil, 0o644))
	err = writeNvidiaCDISpec(filepath.Join(blocked, "kastl-nvidia.json"), []int{0}, true)
	assert.ErrorContains(t, err, "create "+blocked)
}

func TestRemoveNvidiaLeftovers(t *testing.T) {
	var (
		kastlConf   = "/usr/local/nvidia/lib64\n"
		kastlTarget = "/usr/local/nvidia/bin/nvidia-smi"
	)
	tests := []struct {
		name            string
		conf            string // Content of the linker configuration; empty: none.
		linkTarget      string // Target of the nvidia-smi symlink; empty: none.
		cdi             bool
		loaderLinks     bool // Vulkan ICD and EGL vendor symlinks into the bundle.
		wantConfRemoved bool
		wantConfKept    bool
		wantLinkKept    bool
	}{
		{name: "nothing"},
		{name: "kastl's leftovers", conf: kastlConf, linkTarget: kastlTarget, cdi: true, loaderLinks: true, wantConfRemoved: true},
		{name: "only the loader links", loaderLinks: true},
		{name: "foreign conf", conf: "/opt/cuda/lib64\n", wantConfKept: true},
		{name: "foreign symlink", linkTarget: "/opt/cuda/bin/nvidia-smi", wantLinkKept: true},
		{name: "only the symlink", linkTarget: kastlTarget},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			conf := filepath.Join(root, nvidiaLdconfigConf)
			link := filepath.Join(root, nvidiaSMILink)
			cdi := filepath.Join(root, nvidiaCDISpecPath)
			if tt.conf != "" {
				writeTestFile(t, conf, tt.conf)
			}
			if tt.linkTarget != "" {
				require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
				require.NoError(t, os.Symlink(tt.linkTarget, link))
			}
			if tt.cdi {
				writeTestFile(t, cdi, "{}")
			}

			if tt.loaderLinks {
				for _, l := range nvidiaLoaderLinks() {
					require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, l.Link)), 0o755))
					require.NoError(t, os.Symlink(l.Target, filepath.Join(root, l.Link)))
				}
			}

			confRemoved, warnings := removeNvidiaLeftovers(root)
			assert.Empty(t, warnings)
			assert.Equal(t, tt.wantConfRemoved, confRemoved)
			for _, l := range nvidiaLoaderLinks() {
				_, err := os.Lstat(filepath.Join(root, l.Link))
				assert.ErrorIs(t, err, os.ErrNotExist, l.Link)
			}
			_, err := os.Lstat(conf)
			assert.Equal(t, tt.wantConfKept, err == nil, "linker configuration kept")
			_, err = os.Lstat(link)
			assert.Equal(t, tt.wantLinkKept, err == nil, "nvidia-smi symlink kept")
			assert.NoFileExists(t, cdi)
		})
	}
}

func TestRemoveNvidiaLeftoversKeepsNonRegularConf(t *testing.T) {
	root := t.TempDir()
	conf := filepath.Join(root, nvidiaLdconfigConf)
	require.NoError(t, os.MkdirAll(conf, 0o755))

	confRemoved, warnings := removeNvidiaLeftovers(root)
	assert.False(t, confRemoved)
	assert.Empty(t, warnings)
	assert.DirExists(t, conf)
}

func TestRemoveNvidiaLeftoversErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := t.TempDir()
	conf := filepath.Join(root, nvidiaLdconfigConf)
	writeTestFile(t, conf, "/usr/local/nvidia/lib64\n")
	cdi := filepath.Join(root, nvidiaCDISpecPath)
	writeTestFile(t, cdi, "{}")
	for _, dir := range []string{filepath.Dir(conf), filepath.Dir(cdi)} {
		require.NoError(t, os.Chmod(dir, 0o555))
		t.Cleanup(func() {
			_ = os.Chmod(dir, 0o755) // Let t.TempDir remove it.
		})
	}

	confRemoved, warnings := removeNvidiaLeftovers(root)
	assert.False(t, confRemoved)
	require.Len(t, warnings, 2)
	assert.Contains(t, warnings[0], "remove "+conf)
	assert.Contains(t, warnings[1], "remove "+cdi)
}

func TestRemoveIfExists(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	writeTestFile(t, file, "x")

	require.NoError(t, removeIfExists(file))
	assert.NoFileExists(t, file)
	require.NoError(t, removeIfExists(file), "missing")
	writeTestFile(t, file, "x")
	require.NoError(t, removeIfExists(filepath.Join(file, "below")), "file above")
}
