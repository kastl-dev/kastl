package gpu

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pciIDs is a small excerpt of the PCI ID database.
const pciIDs = `# PCI ID database
10de  NVIDIA Corporation
	2684  AD102 [GeForce RTX 4090]
		10de 167c  RTX 4090 Founders Edition
	22ba  AD102 High Definition Audio Controller
# a comment inside the vendor
	2B85  GB202 [GeForce RTX 5090]
10df  Emulex Corporation
	1ae5  LP6000 TachyonLite
	9999  Not NVIDIA
`

// fakePCIDevice describes a device of the fake sysfs.
type fakePCIDevice struct {
	address string
	vendor  string
	class   string
	device  string
	// driver is the bound driver, empty for none.
	driver string
	// group is the IOMMU group, -1 for none.
	group int
	// vfio creates vfio-dev/vfio<n> with n = vfio-1 (0: none).
	vfio int
	// config is the content of the config file, nil for none.
	config []byte
	// powerState is the content of power_state, empty for none.
	powerState string
}

// fakeSysfs builds /sys with the PCI devices and their IOMMU groups.
func fakeSysfs(t *testing.T, devices ...fakePCIDevice) string {
	t.Helper()
	sys := t.TempDir()
	devicesDir := filepath.Join(sys, "bus", "pci", "devices")
	require.NoError(t, os.MkdirAll(devicesDir, 0o755))
	for _, d := range devices {
		dir := filepath.Join(devicesDir, d.address)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		for name, value := range map[string]string{"vendor": d.vendor, "class": d.class, "device": d.device} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o644))
		}
		if d.driver != "" {
			require.NoError(t, os.Symlink("../../../bus/pci/drivers/"+d.driver, filepath.Join(dir, "driver")))
		}
		if d.group >= 0 {
			groupDir := filepath.Join(sys, "kernel", "iommu_groups", strconv.Itoa(d.group))
			require.NoError(t, os.MkdirAll(filepath.Join(groupDir, "devices"), 0o755))
			require.NoError(t, os.Symlink(dir, filepath.Join(groupDir, "devices", d.address)))
			require.NoError(t, os.Symlink(groupDir, filepath.Join(dir, "iommu_group")))
		}
		if d.vfio > 0 {
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "vfio-dev", "vfio"+strconv.Itoa(d.vfio-1)), 0o755))
		}
		if d.config != nil {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config"), d.config, 0o644))
		}
		if d.powerState != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "power_state"), []byte(d.powerState+"\n"), 0o644))
		}
	}
	return sys
}

// writePCIIDs writes the fake PCI ID database.
func writePCIIDs(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pci.ids")
	require.NoError(t, os.WriteFile(path, []byte(pciIDs), 0o644))
	return path
}

func TestHostList(t *testing.T) {
	sys := fakeSysfs(t,
		fakePCIDevice{address: "0000:02:00.0", vendor: "0x10de", class: "0x030000", device: "0x2b85", driver: "nvidia", group: 14},
		fakePCIDevice{address: "0000:01:00.0", vendor: "0x10de", class: "0x030200", device: "0x2684", driver: "vfio-pci", group: 13, vfio: 1},
		fakePCIDevice{address: "0000:01:00.1", vendor: "0x10de", class: "0x040300", device: "0x22ba", driver: "snd_hda_intel", group: 13},
		fakePCIDevice{address: "0000:00:01.0", vendor: "0x8086", class: "0x060400", device: "0xa70d", driver: "pcieport", group: 13},
		fakePCIDevice{address: "0000:00:02.0", vendor: "0x8086", class: "0x030000", device: "0xa780", driver: "i915", group: 0},
		fakePCIDevice{address: "0000:03:00.0", vendor: "0x10de", class: "0x030000", device: "0x1234", group: -1},
	)
	host := Host{Sysfs: sys, Dev: "/fake/dev", PCIIDs: writePCIIDs(t)}

	devices, err := host.List()
	require.NoError(t, err)
	want := []Device{
		{
			Address:    "0000:01:00.0",
			Model:      "AD102 [GeForce RTX 4090]",
			Driver:     "vfio-pci",
			IOMMUGroup: 13,
			Group: []GroupMember{
				{Address: "0000:00:01.0", Class: "0x060400", Driver: "pcieport"},
				{Address: "0000:01:00.1", Class: "0x040300", Driver: "snd_hda_intel"},
			},
			VFIODevice: "/fake/dev/vfio/devices/vfio0",
		},
		{Address: "0000:02:00.0", Model: "GB202 [GeForce RTX 5090]", Driver: "nvidia", IOMMUGroup: 14},
		{Address: "0000:03:00.0", Model: "NVIDIA 10de:1234", IOMMUGroup: -1},
	}
	assert.Equal(t, want, devices)
}

func TestHostListWithoutPCIBusOrNames(t *testing.T) {
	devices, err := Host{Sysfs: t.TempDir()}.List()
	require.NoError(t, err)
	assert.Empty(t, devices)

	sys := fakeSysfs(t, fakePCIDevice{address: "0000:01:00.0", vendor: "0x10de", class: "0x030000", device: "0x2684", group: -1})
	for _, ids := range []string{"", filepath.Join(t.TempDir(), "missing")} {
		devices, err = Host{Sysfs: sys, PCIIDs: ids}.List()
		require.NoError(t, err)
		require.Len(t, devices, 1)
		assert.Equal(t, "NVIDIA 10de:2684", devices[0].Model)
	}
}

func TestHostListInvalidGroup(t *testing.T) {
	sys := fakeSysfs(t, fakePCIDevice{address: "0000:01:00.0", vendor: "0x10de", class: "0x030000", device: "0x2684", group: -1})
	require.NoError(t, os.Symlink("../../kernel/iommu_groups/x", filepath.Join(sys, "bus", "pci", "devices", "0000:01:00.0", "iommu_group")))
	_, err := Host{Sysfs: sys}.List()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `invalid IOMMU group "x"`)
}

func TestLoadPCINames(t *testing.T) {
	names := loadPCINames(writePCIIDs(t))
	assert.Equal(t, pciNames{
		"2684": "AD102 [GeForce RTX 4090]",
		"22ba": "AD102 High Definition Audio Controller",
		"2b85": "GB202 [GeForce RTX 5090]",
	}, names, "subsystem lines and the next vendor are skipped")
}

func TestHostGet(t *testing.T) {
	sys := fakeSysfs(t,
		fakePCIDevice{address: "0000:01:00.0", vendor: "0x10de", class: "0x030000", device: "0x2684", driver: "nvidia", group: 1},
		fakePCIDevice{address: "0000:01:00.1", vendor: "0x10de", class: "0x040300", device: "0x22ba", group: 1},
		fakePCIDevice{address: "0000:00:02.0", vendor: "0x8086", class: "0x030000", device: "0xa780", group: 0},
	)
	host := Host{Sysfs: sys, Dev: "/dev", PCIIDs: writePCIIDs(t)}

	tests := []struct {
		name    string
		address string
		wantErr string
	}{
		{name: "GPU", address: "0000:01:00.0"},
		{name: "missing", address: "0000:09:00.0", wantErr: "PCI device 0000:09:00.0 not found"},
		{name: "not NVIDIA", address: "0000:00:02.0", wantErr: "not an NVIDIA device"},
		{name: "NVIDIA audio", address: "0000:01:00.1", wantErr: "not a GPU"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			device, err := host.Get(tt.address)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, Device{
				Address:    "0000:01:00.0",
				Model:      "AD102 [GeForce RTX 4090]",
				Driver:     "nvidia",
				IOMMUGroup: 1,
				Group:      []GroupMember{{Address: "0000:01:00.1", Class: "0x040300"}},
			}, device)
		})
	}
}

func TestHostProblems(t *testing.T) {
	dev := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dev, "vfio", "devices"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dev, "iommu"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dev, "vfio", "devices", "vfio0"), nil, 0o600))
	host := Host{Dev: dev}
	ready := Device{
		Address:    "0000:01:00.0",
		Driver:     "vfio-pci",
		IOMMUGroup: 13,
		VFIODevice: filepath.Join(dev, "vfio", "devices", "vfio0"),
	}

	tests := []struct {
		name   string
		host   Host
		modify func(d *Device)
		want   []string
	}{
		{name: "ready", modify: func(*Device) {}},
		{
			name: "ready with bridge, vfio-pci and unbound members",
			modify: func(d *Device) {
				d.Group = []GroupMember{
					{Address: "0000:00:01.0", Class: "0x060400", Driver: "pcieport"},
					{Address: "0000:01:00.1", Class: "0x040300", Driver: "vfio-pci"},
					{Address: "0000:01:00.2", Class: "0x0c0330"},
				}
			},
		},
		{
			name:   "no IOMMU group",
			modify: func(d *Device) { d.IOMMUGroup = -1 },
			want:   []string{"no IOMMU group: enable the IOMMU"},
		},
		{
			name:   "bound to nvidia",
			modify: func(d *Device) { d.Driver = "nvidia"; d.VFIODevice = "" },
			want:   []string{"bound to nvidia, not vfio-pci: run 'sudo kastl gpu setup 0000:01:00.0'"},
		},
		{
			name:   "no driver",
			modify: func(d *Device) { d.Driver = ""; d.VFIODevice = "" },
			want:   []string{"bound to no driver, not vfio-pci"},
		},
		{
			name: "group member bound to snd_hda_intel",
			modify: func(d *Device) {
				d.Group = []GroupMember{
					{Address: "0000:00:01.0", Class: "0x060400", Driver: "pcieport"},
					{Address: "0000:01:00.1", Class: "0x040300", Driver: "snd_hda_intel"},
				}
			},
			want: []string{"IOMMU group 13 also holds 0000:01:00.1 (bound to snd_hda_intel): it must be bound to vfio-pci too ('sudo kastl gpu setup 0000:01:00.0' binds the whole group)"},
		},
		{
			name:   "unresponsive",
			modify: func(d *Device) { d.Unresponsive = true; d.PowerState = "D3cold" },
			want: []string{"the GPU does not respond (its PCI config space reads 0xffff, power state D3cold): " +
				"it lost power and the host cannot wake it, a VM would not see it; reboot the host"},
		},
		{
			name:   "unresponsive without power state",
			modify: func(d *Device) { d.Unresponsive = true },
			want:   []string{"(its PCI config space reads 0xffff): it lost power"},
		},
		{
			name:   "vfio-pci without vfio-dev",
			modify: func(d *Device) { d.VFIODevice = "" },
			want:   []string{"no VFIO device node (vfio-dev)"},
		},
		{
			name:   "VFIO device node missing",
			modify: func(d *Device) { d.VFIODevice = filepath.Join(dev, "vfio", "devices", "vfio7") },
			want:   []string{filepath.Join(dev, "vfio", "devices", "vfio7") + ": no such file or directory ('sudo kastl gpu setup 0000:01:00.0' gives the group kvm access"},
		},
		{
			name:   "iommu missing",
			host:   Host{Dev: t.TempDir()},
			modify: func(*Device) {},
			want:   []string{"/iommu: no such file or directory"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			device := ready
			tt.modify(&device)
			h := host
			if tt.host.Dev != "" {
				h = tt.host
			}
			problems := h.Problems(device, 0)
			require.Len(t, problems, len(tt.want), strings.Join(problems, "\n"))
			for i, want := range tt.want {
				assert.Contains(t, problems[i], want)
			}
		})
	}
}

func TestHostProblemsNotWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can access any file")
	}
	dev := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dev, "vfio", "devices"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dev, "iommu"), nil, 0o400))
	require.NoError(t, os.WriteFile(filepath.Join(dev, "vfio", "devices", "vfio0"), nil, 0o600))
	device := Device{Address: "0000:01:00.0", Driver: "vfio-pci", IOMMUGroup: 1, VFIODevice: filepath.Join(dev, "vfio", "devices", "vfio0")}

	problems := Host{Dev: dev}.Problems(device, 0)
	require.Len(t, problems, 1)
	assert.Contains(t, problems[0], filepath.Join(dev, "iommu")+": permission denied")
}

func TestHostProblemsMemlock(t *testing.T) {
	device := Device{Address: "0000:01:00.0", Driver: "nvidia", IOMMUGroup: 1}
	// An absurd VM size exceeds any finite limit; with an unlimited one there is no problem.
	problems := Host{Dev: t.TempDir()}.Problems(device, 1<<62)
	require.NotEmpty(t, problems)
	assert.Contains(t, problems[0], "bound to nvidia")
	for _, p := range problems[1:] {
		assert.Contains(t, p, "locked-memory limit")
	}
}

func TestModelCache(t *testing.T) {
	sys := fakeSysfs(t, fakePCIDevice{address: "0000:01:00.0", vendor: nvidiaVendor, class: "0x030000", device: "0x2684", group: -1})
	ids := writePCIIDs(t)
	cache := NewModelCache(Host{Sysfs: sys, PCIIDs: ids})

	assert.Equal(t, "0000:01:00.0 AD102 [GeForce RTX 4090]", cache.Describe("0000:01:00.0"))
	assert.Equal(t, "0000:02:00.0 (not found on this host)", cache.Describe("0000:02:00.0"))

	// The database is read once.
	require.NoError(t, os.Remove(ids))
	assert.Equal(t, "0000:01:00.0 AD102 [GeForce RTX 4090]", cache.Describe("0000:01:00.0"))
}

func TestHostGetUnresponsive(t *testing.T) {
	sys := fakeSysfs(t,
		// Lost power: the cached vendor file still says NVIDIA, the config space reads all ones.
		fakePCIDevice{address: "0000:02:00.0", vendor: "0x10de", class: "0x030000", driver: "vfio-pci", group: 13,
			config: []byte{0xff, 0xff, 0xff, 0xff}, powerState: "D3cold"},
		fakePCIDevice{address: "0000:03:00.0", vendor: "0x10de", class: "0x030000", driver: "vfio-pci", group: 14,
			config: []byte{0xde, 0x10, 0x83, 0x27}, powerState: "D0"},
		// Config not readable (fake sysfs without the file): unknown, not reported.
		fakePCIDevice{address: "0000:04:00.0", vendor: "0x10de", class: "0x030000", driver: "vfio-pci", group: 15},
		// Shorter than a vendor ID: unknown.
		fakePCIDevice{address: "0000:05:00.0", vendor: "0x10de", class: "0x030000", driver: "vfio-pci", group: 16,
			config: []byte{0xff}},
	)
	host := Host{Sysfs: sys}

	device, err := host.Get("0000:02:00.0")
	require.NoError(t, err)
	assert.True(t, device.Unresponsive)
	assert.Equal(t, "D3cold", device.PowerState)

	for _, address := range []string{"0000:03:00.0", "0000:04:00.0", "0000:05:00.0"} {
		device, err = host.Get(address)
		require.NoError(t, err)
		assert.False(t, device.Unresponsive, address)
	}
}
