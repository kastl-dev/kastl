package gpu

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	// nvidiaVendor is the PCI vendor ID of NVIDIA.
	nvidiaVendor = "0x10de"
	// vfioDriver is the host driver a passed-through device must be bound to.
	vfioDriver = "vfio-pci"
	// pciIDsFile is the usual location of the PCI ID database (for model names).
	pciIDsFile = "/usr/share/hwdata/pci.ids"
)

// Host holds the host paths of GPU inspection and setup; tests point them to fake trees.
type Host struct {
	// Sysfs is /sys.
	Sysfs string
	// Kastl is /dev.
	Dev string
	// Proc is /proc (processes using a GPU, for 'kastl gpu setup').
	Proc string
	// PCIIDs is the PCI ID database (optional; only for model names).
	PCIIDs string
}

// RealHost returns the paths of the running host.
func RealHost() Host {
	return Host{Sysfs: "/sys", Dev: "/dev", Proc: "/proc", PCIIDs: pciIDsFile}
}

// Device is an NVIDIA GPU of the host (PCI class "display controller").
type Device struct {
	// Address is the PCI address, e.g. 0000:01:00.0.
	Address string
	// Model is the name from the PCI ID database, or vendor:device IDs without one.
	Model string
	// Driver is the bound host driver (e.g. nvidia, vfio-pci), empty if none.
	Driver string
	// IOMMUGroup is the IOMMU group number, -1 without IOMMU.
	IOMMUGroup int
	// Group are the other devices of the IOMMU group; VFIO passes the whole group.
	Group []GroupMember
	// VFIODevice is the VFIO character device (/dev/vfio/devices/vfioN) while bound to
	// vfio-pci, empty otherwise.
	VFIODevice string
	// PowerState is the PCI power state (D0, D3hot, D3cold), empty if unknown.
	PowerState string
	// Unresponsive reports that the device's config space reads as all ones: it lost power
	// (D3cold) and could not be woken, or fell off the bus. A VM would get a device that the
	// guest sees as an empty slot.
	Unresponsive bool
}

// GroupMember is another device in the IOMMU group of a GPU.
type GroupMember struct {
	Address string
	// Class is the PCI class, e.g. 0x040300 (audio).
	Class  string
	Driver string
}

// bridge reports whether the member is a PCI bridge, which stays with its host driver.
func (m GroupMember) bridge() bool {
	return strings.HasPrefix(m.Class, "0x0604")
}

// List returns the NVIDIA GPUs of the host, sorted by address.
func (h Host) List() ([]Device, error) {
	devicesDir := filepath.Join(h.Sysfs, "bus", "pci", "devices")
	entries, err := os.ReadDir(devicesDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // No PCI bus.
	}
	if err != nil {
		return nil, fmt.Errorf("list PCI devices: %w", err)
	}

	names := loadPCINames(h.PCIIDs)
	var devices []Device
	for _, e := range entries {
		dir := filepath.Join(devicesDir, e.Name())
		if readTrimmed(filepath.Join(dir, "vendor")) != nvidiaVendor {
			continue
		}
		// Class 0x03xxxx: display controllers (VGA 0x0300, 3D 0x0302). NVIDIA's audio and USB
		// functions are group members, not GPUs.
		if !strings.HasPrefix(readTrimmed(filepath.Join(dir, "class")), "0x03") {
			continue
		}
		device, err := h.inspect(e.Name(), names)
		if err != nil {
			return nil, err
		}
		devices = append(devices, device)
	}
	slices.SortFunc(devices, func(a, b Device) int { return strings.Compare(a.Address, b.Address) })
	return devices, nil
}

// Get returns the GPU at address, which must be normalized (config.ParsePCIAddress).
func (h Host) Get(address string) (Device, error) {
	dir := filepath.Join(h.Sysfs, "bus", "pci", "devices", address)
	_, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return Device{}, fmt.Errorf("PCI device %s not found (see 'kastl gpu list')", address)
	}
	if err != nil {
		return Device{}, fmt.Errorf("PCI device %s: %w", address, err)
	}
	if readTrimmed(filepath.Join(dir, "vendor")) != nvidiaVendor {
		return Device{}, fmt.Errorf("PCI device %s is not an NVIDIA device", address)
	}
	if !strings.HasPrefix(readTrimmed(filepath.Join(dir, "class")), "0x03") {
		return Device{}, fmt.Errorf("PCI device %s is not a GPU", address)
	}
	return h.inspect(address, loadPCINames(h.PCIIDs))
}

// inspect reads driver, IOMMU group and VFIO device of the GPU at address.
func (h Host) inspect(address string, names pciNames) (Device, error) {
	dir := filepath.Join(h.Sysfs, "bus", "pci", "devices", address)
	device := Device{
		Address:    address,
		Model:      names.model(readTrimmed(filepath.Join(dir, "device"))),
		Driver:     linkBase(filepath.Join(dir, "driver")),
		IOMMUGroup: -1,
	}

	group := linkBase(filepath.Join(dir, "iommu_group"))
	if group != "" {
		number, err := strconv.Atoi(group)
		if err != nil {
			return Device{}, fmt.Errorf("GPU %s: invalid IOMMU group %q", address, group)
		}
		device.IOMMUGroup = number
		members, err := os.ReadDir(filepath.Join(dir, "iommu_group", "devices"))
		if err != nil {
			return Device{}, fmt.Errorf("GPU %s: list IOMMU group: %w", address, err)
		}
		for _, m := range members {
			if m.Name() == address {
				continue
			}
			memberDir := filepath.Join(h.Sysfs, "bus", "pci", "devices", m.Name())
			device.Group = append(device.Group, GroupMember{
				Address: m.Name(),
				Class:   readTrimmed(filepath.Join(memberDir, "class")),
				Driver:  linkBase(filepath.Join(memberDir, "driver")),
			})
		}
	}

	vfio, err := os.ReadDir(filepath.Join(dir, "vfio-dev"))
	if err == nil && len(vfio) == 1 {
		device.VFIODevice = filepath.Join(h.Dev, "vfio", "devices", vfio[0].Name())
	}
	device.PowerState = readTrimmed(filepath.Join(dir, "power_state"))
	device.Unresponsive = unresponsive(filepath.Join(dir, "config"))
	return device, nil
}

// unresponsive reports whether the vendor ID in the PCI config space at path reads as 0xffff,
// what a device without power or off the bus returns. The sysfs vendor file is cached from the
// boot; reading config (the first 64 bytes are readable without root) asks the device and
// wakes it from runtime suspend first, as lspci does. Unreadable counts as responsive (unknown).
func unresponsive(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() {
		_ = f.Close() // Read only.
	}()
	var vendor [2]byte
	_, err = io.ReadFull(f, vendor[:])
	return err == nil && vendor == [2]byte{0xff, 0xff}
}

// Problems returns what keeps the GPU from being passed through to a VM, each with a hint how
// to fix it; empty if it is ready. memory is the VM memory in bytes (pinned for DMA), 0 to skip
// that check.
func (h Host) Problems(device Device, memory int64) []string {
	var problems []string
	if device.IOMMUGroup < 0 {
		problems = append(problems, "no IOMMU group: enable the IOMMU (intel_iommu=on or amd_iommu=on on the "+
			"host kernel command line, VT-d/AMD-Vi in the firmware)")
	}
	if device.Driver != vfioDriver {
		current := device.Driver
		if current == "" {
			current = "no driver"
		}
		problems = append(problems, fmt.Sprintf("bound to %s, not vfio-pci: run 'sudo kastl gpu setup %s'", current, device.Address))
	}
	if device.Unresponsive {
		problems = append(problems, UnresponsiveProblem(device))
	}
	for _, member := range device.Group {
		if member.bridge() || member.Driver == vfioDriver || member.Driver == "" {
			continue
		}
		problems = append(problems, fmt.Sprintf("IOMMU group %d also holds %s (bound to %s): it must be bound to "+
			"vfio-pci too ('sudo kastl gpu setup %s' binds the whole group)", device.IOMMUGroup, member.Address, member.Driver, device.Address))
	}
	if device.Driver == vfioDriver {
		if device.VFIODevice == "" {
			problems = append(problems, "no VFIO device node (vfio-dev): the host kernel needs CONFIG_VFIO_DEVICE_CDEV and iommufd")
		} else {
			problems = append(problems, accessProblems(device.VFIODevice, device.Address)...)
		}
		problems = append(problems, accessProblems(filepath.Join(h.Dev, "iommu"), device.Address)...)
	}
	if memory > 0 {
		problem := memlockProblem(memory)
		if problem != "" {
			problems = append(problems, problem)
		}
	}
	return problems
}

// UnresponsiveProblem explains an unresponsive device (Device.Unresponsive) and what helps.
func UnresponsiveProblem(device Device) string {
	state := ""
	if device.PowerState != "" {
		state = ", power state " + device.PowerState
	}
	return fmt.Sprintf("the GPU does not respond (its PCI config space reads 0xffff%s): it lost power and the "+
		"host cannot wake it, a VM would not see it; reboot the host (power it off if a reboot is not enough). "+
		"'sudo kastl gpu setup %s' of this kastl keeps it powered from then on", state, device.Address)
}

// accessProblems reports a device node the current user cannot read and write.
func accessProblems(path, address string) []string {
	err := unix.Access(path, unix.R_OK|unix.W_OK)
	if err == nil {
		return nil
	}
	return []string{fmt.Sprintf("%s: %v ('sudo kastl gpu setup %s' gives the group %s access; are you in it?)", path, err, address, SetupGroup)}
}

// memlockProblem reports a locked-memory limit too small to pin the VM memory for DMA.
func memlockProblem(memory int64) string {
	var limit unix.Rlimit
	err := unix.Getrlimit(unix.RLIMIT_MEMLOCK, &limit)
	if err != nil {
		return fmt.Sprintf("read the locked-memory limit: %v", err)
	}
	if limit.Max == unix.RLIM_INFINITY || limit.Max >= uint64(memory) {
		return ""
	}
	return fmt.Sprintf("locked-memory limit (ulimit -l) is %d MiB, the VM pins %d MiB for DMA: raise the hard limit "+
		"('sudo kastl gpu setup <address>' sets it for the group %s and systemd user services; log in again afterwards)",
		limit.Max>>20, memory>>20, SetupGroup)
}

// RaiseMemlock raises the soft locked-memory limit of the current process to its hard limit
// and reports an error if that is below memory: cloud-hypervisor inherits the limit and must
// pin the whole VM memory for a passed-through device.
func RaiseMemlock(memory int64) error {
	var limit unix.Rlimit
	err := unix.Getrlimit(unix.RLIMIT_MEMLOCK, &limit)
	if err != nil {
		return fmt.Errorf("read the locked-memory limit: %w", err)
	}
	if limit.Max != unix.RLIM_INFINITY && limit.Max < uint64(memory) {
		return errors.New(memlockProblem(memory))
	}
	limit.Cur = limit.Max
	err = unix.Setrlimit(unix.RLIMIT_MEMLOCK, &limit)
	if err != nil {
		return fmt.Errorf("raise the locked-memory limit: %w", err)
	}
	return nil
}

// readTrimmed returns the trimmed content of a small sysfs file, empty on errors.
func readTrimmed(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// linkBase returns the last element of the symlink target at path, empty if it is no link.
func linkBase(path string) string {
	target, err := os.Readlink(path)
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

// pciNames maps NVIDIA device IDs (lower-case hex without 0x) to model names.
type pciNames map[string]string

// model returns the name of the NVIDIA device with the sysfs ID (e.g. 0x2684).
func (n pciNames) model(deviceID string) string {
	id := strings.TrimPrefix(deviceID, "0x")
	name := n[id]
	if name != "" {
		return name
	}
	return "NVIDIA 10de:" + id
}

// loadPCINames reads the NVIDIA device names of the PCI ID database at path. A missing or
// unreadable database yields no names.
func loadPCINames(path string) pciNames {
	names := pciNames{}
	if path == "" {
		return names
	}
	f, err := os.Open(path)
	if err != nil {
		return names
	}
	defer func() {
		_ = f.Close() // Read-only.
	}()
	inNVIDIA := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "10de  "):
			inNVIDIA = true
		case inNVIDIA && len(line) > 0 && line[0] != '\t' && line[0] != '#':
			return names // The next vendor starts.
		case inNVIDIA && strings.HasPrefix(line, "\t") && !strings.HasPrefix(line, "\t\t"):
			id, name, ok := strings.Cut(strings.TrimPrefix(line, "\t"), "  ")
			if ok {
				names[strings.ToLower(id)] = strings.TrimSpace(name)
			}
		}
	}
	return names
}

// ModelCache describes GPUs for a display that refreshes often (kastl ui): it reads the PCI ID
// database once instead of on every call. Safe for concurrent use.
type ModelCache struct {
	host  Host
	once  sync.Once
	names pciNames
}

// NewModelCache returns a ModelCache for the GPUs of host.
func NewModelCache(host Host) *ModelCache {
	return &ModelCache{host: host}
}

// Describe returns "<address> <model>" for the PCI device at address, or the address marked
// "(not found on this host)".
func (c *ModelCache) Describe(address string) string {
	deviceID := readTrimmed(filepath.Join(c.host.Sysfs, "bus", "pci", "devices", address, "device"))
	if deviceID == "" {
		return address + " (not found on this host)"
	}
	c.once.Do(func() { c.names = loadPCINames(c.host.PCIIDs) })
	return address + " " + c.names.model(deviceID)
}

// DeviceNodes returns the device nodes cloud-hypervisor opens to pass the GPUs at addresses
// through: /dev/iommu and the VFIO device node of each (bound to vfio-pci).
func (h Host) DeviceNodes(addresses []string) ([]string, error) {
	nodes := []string{filepath.Join(h.Dev, "iommu")}
	for _, address := range addresses {
		device, err := h.Get(address)
		if err != nil {
			return nil, err
		}
		if device.VFIODevice == "" {
			return nil, fmt.Errorf("GPU %s has no VFIO device node (bound to %s, not vfio-pci?)", address, device.Driver)
		}
		nodes = append(nodes, device.VFIODevice)
	}
	return nodes, nil
}

// CheckAccess reports the device nodes of the GPUs at addresses (DeviceNodes) that the current
// process cannot read and write, which cloud-hypervisor, started by it, needs.
func (h Host) CheckAccess(addresses []string) error {
	nodes, err := h.DeviceNodes(addresses)
	if err != nil {
		return err
	}
	var denied []string
	for _, node := range nodes {
		err = unix.Access(node, unix.R_OK|unix.W_OK)
		if err != nil {
			denied = append(denied, fmt.Sprintf("%s: %v", node, err))
		}
	}
	if len(denied) > 0 {
		return errors.New(strings.Join(denied, "; "))
	}
	return nil
}
