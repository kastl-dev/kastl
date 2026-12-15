package inventory

import (
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/egress"
	"github.com/kastl-dev/kastl/internal/state"
)

// ClockTicks is the Linux USER_HZ used for CPU times in /proc (100 on all common platforms).
const ClockTicks = 100

// Resources are the configured and used resources of a VM.
type Resources struct {
	// CPUs and MemoryBytes are the VM settings: the actual values of a running VM,
	// otherwise the project config. Zero if unknown.
	CPUs        int
	MemoryBytes int64
	// RSSBytes is the host memory used by the cloud-hypervisor process (guest RAM touched
	// so far plus VMM overhead). Zero if unknown or stopped.
	RSSBytes int64
	// CPUTicks is the cumulative user+system CPU time of cloud-hypervisor in ClockTicks.
	CPUTicks uint64
	// SampledAt is when CPUTicks was read.
	SampledAt time.Time
	// ConfiguredCPUs and ConfiguredMemoryBytes are the values of the effective config
	// (project config plus local override). For a running VM they show changes that need
	// a restart. Zero if unknown.
	ConfiguredCPUs        int
	ConfiguredMemoryBytes int64
	// Nested and ConfiguredNested are vm.nested of the running VM and of the effective
	// config, compared only if both CPU values are known.
	Nested           bool
	ConfiguredNested bool
	// Mounts and ConfiguredMounts describe the mounts of the running VM and of the
	// effective config (config.Mount.String). MountsKnown is set if both are known.
	Mounts           []string
	ConfiguredMounts []string
	MountsKnown      bool
	// DataDiskBytes is the size of the data disk of a running VM and
	// ConfiguredDataDiskBytes the size vm.dataDisk of the local override grows it to on the
	// next start (the repository config grows it only once confirmed, see DataDiskGrowTo).
	// Zero if unknown or unset.
	DataDiskBytes           int64
	ConfiguredDataDiskBytes int64
	// DataDiskGrowFrom and DataDiskGrowTo are the size of the data disk and the larger
	// vm.dataDisk of the repository config, if the local override sets none: kastl start grows
	// the disk to it only once confirmed (the value may come from the VM). Zero otherwise.
	DataDiskGrowFrom int64
	DataDiskGrowTo   int64
	// AllowPrivate and ConfiguredAllowPrivate are network.allowPrivate of the running VM
	// and of the effective config. AllowPrivateKnown is set if both are known and the VM
	// and the config have internet access.
	AllowPrivate           []netip.Prefix
	ConfiguredAllowPrivate []netip.Prefix
	AllowPrivateKnown      bool
	// AllowHosts are the host names of network.allowPrivate of the running VM with the
	// addresses they were resolved to at its start, ConfiguredAllowHosts those of the
	// effective config. Compared like AllowPrivate.
	AllowHosts           map[string][]netip.Addr
	ConfiguredAllowHosts []string
	// GPUs are the GPUs (PCI addresses) passed through to the running VM, otherwise those the
	// effective config assigns (vm.gpus of the override); ConfiguredGPUs are the latter.
	// GPUsKnown is set if both are known. GPUNeeded is vm.gpu of the repository config (see
	// GPUAutomatic).
	GPUs           []string
	ConfiguredGPUs []string
	GPUsKnown      bool
	GPUNeeded      bool
	// Egress and ConfiguredEgress describe network.internet, the credentials and
	// network.hostPorts of the running VM and of the effective config (see egressSettings);
	// EgressKnown is set if both are known.
	Egress           EgressSettings
	ConfiguredEgress EgressSettings
	EgressKnown      bool
}

// PendingChanges describes the settings a running VM would get on restart, e.g.
// ["cpus 2 → 8", "memory 4G → 16G"]. It is empty for stopped VMs or unknown values.
func (r Resources) PendingChanges() []string {
	var changes []string
	if r.CPUs != 0 && r.ConfiguredCPUs != 0 && r.CPUs != r.ConfiguredCPUs {
		changes = append(changes, fmt.Sprintf("cpus %d → %d", r.CPUs, r.ConfiguredCPUs))
	}
	if r.MemoryBytes != 0 && r.ConfiguredMemoryBytes != 0 && r.MemoryBytes != r.ConfiguredMemoryBytes {
		changes = append(changes, fmt.Sprintf("memory %s → %s", sizeString(r.MemoryBytes), sizeString(r.ConfiguredMemoryBytes)))
	}
	if r.CPUs != 0 && r.ConfiguredCPUs != 0 && r.Nested != r.ConfiguredNested {
		changes = append(changes, fmt.Sprintf("nested %s → %s", onOff(r.Nested), onOff(r.ConfiguredNested)))
	}
	if r.MountsKnown && !slices.Equal(r.Mounts, r.ConfiguredMounts) {
		changes = append(changes, "mounts")
	}
	if r.AllowPrivateKnown && (!slices.Equal(r.AllowPrivate, r.ConfiguredAllowPrivate) ||
		!slices.Equal(slices.Sorted(maps.Keys(r.AllowHosts)), slices.Sorted(slices.Values(r.ConfiguredAllowHosts)))) {
		changes = append(changes, "allowPrivate")
	}
	switch {
	case !r.GPUsKnown:
	case r.GPUAutomatic():
		// Picked on start: any GPU is right, only a VM that runs without one is not.
		if len(r.GPUs) == 0 {
			changes = append(changes, "gpus none → automatic")
		}
	case !slices.Equal(r.GPUs, r.ConfiguredGPUs):
		changes = append(changes, fmt.Sprintf("gpus %s → %s", gpuList(r.GPUs), gpuList(r.ConfiguredGPUs)))
	}
	if r.EgressKnown {
		if r.Egress.Internet != r.ConfiguredEgress.Internet {
			changes = append(changes, "internet")
		}
		if r.Egress.Credentials != r.ConfiguredEgress.Credentials {
			changes = append(changes, "credentials")
		}
		if r.Egress.HostPorts != r.ConfiguredEgress.HostPorts {
			changes = append(changes, "hostPorts")
		}
	}
	if r.DataDiskBytes != 0 && r.ConfiguredDataDiskBytes > r.DataDiskBytes {
		changes = append(changes, fmt.Sprintf("dataDisk %s → %s", sizeString(r.DataDiskBytes), sizeString(r.ConfiguredDataDiskBytes)))
	}
	return changes
}

// onOff formats a boolean setting.
func onOff(enabled bool) string {
	if enabled {
		return "on"
	}
	return "off"
}

// sizeString formats a size in the notation of the config, e.g. "16G" or "512M".
func sizeString(n int64) string {
	switch {
	case n%(1<<30) == 0:
		return fmt.Sprintf("%dG", n>>30)
	case n%(1<<20) == 0:
		return fmt.Sprintf("%dM", n>>20)
	default:
		return strconv.FormatInt(n, 10)
	}
}

// ReadResources collects the configured and used resources of a VM. The configured values
// include its local override (see config.LoadEffective).
func ReadResources(paths state.Paths, vmID, workspace string, running bool) Resources {
	var (
		res      Resources
		cfg      *config.Config
		override *config.Override
	)
	if workspace != "" {
		// Errors are not reported here: a missing or invalid repository config leaves the
		// values unknown, and an invalid override still yields the repository config.
		cfg, override, _, _ = config.LoadEffective(workspace, vmID)
		if cfg != nil {
			res.ConfiguredCPUs = cfg.VM.CPUs
			res.ConfiguredNested = cfg.VM.Nested
			res.ConfiguredMemoryBytes, _ = config.ParseSize(cfg.VM.Memory) // Validated by Load.
			res.ConfiguredGPUs, res.GPUNeeded = cfg.VM.GPUs, cfg.VM.GPU
			if override == nil || override.VM.DataDisk == "" {
				res.DataDiskGrowFrom, res.DataDiskGrowTo = repoDataDiskGrowth(paths, cfg.VM.DataDisk)
			}
		}
	}
	if running {
		var spec daemon.Spec
		err := state.ReadJSON(paths.DaemonSpec(), &spec)
		if err == nil {
			res.CPUs, res.MemoryBytes, res.Nested = spec.VM.CPUs, spec.VM.MemoryBytes, spec.VM.Nested
			res.GPUs = spec.VM.GPUs
			res.GPUsKnown = cfg != nil
			if cfg != nil {
				res.Mounts, res.ConfiguredMounts, res.MountsKnown = spec.Mounts, config.MountStrings(cfg.Mounts), true
			}
			if cfg != nil {
				res.Egress, res.ConfiguredEgress, res.EgressKnown = runningEgress(spec), configuredEgress(cfg), true
			}
			if (spec.VM.PasstSocket != "" || spec.Egress != nil) && cfg != nil && cfg.Network.InternetEnabled() {
				res.AllowPrivate, res.ConfiguredAllowPrivate, res.AllowPrivateKnown = spec.AllowPrivate, cfg.Network.AllowPrivate, true
				res.AllowHosts, res.ConfiguredAllowHosts = spec.AllowHosts, cfg.Network.AllowHosts
			}
		}
		if override != nil && override.VM.DataDisk != "" {
			size, err := config.ParseSize(override.VM.DataDisk) // Validated by ParseOverride.
			current, statErr := paths.DataDiskSize()
			if err == nil && statErr == nil {
				res.DataDiskBytes, res.ConfiguredDataDiskBytes = current, state.AlignDiskSize(size)
			}
		}
		res.RSSBytes, res.CPUTicks, res.SampledAt = vmmUsage(paths.VMMPIDFile())
	}

	if res.CPUs == 0 {
		res.CPUs, res.MemoryBytes, res.Nested = res.ConfiguredCPUs, res.ConfiguredMemoryBytes, res.ConfiguredNested
		res.GPUs = res.ConfiguredGPUs
	}
	return res
}

// vmmUsage reads memory and CPU time of the cloud-hypervisor process.
// It returns zeros if the PID file is missing or points to another process.
func vmmUsage(pidFile string) (int64, uint64, time.Time) {
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return 0, 0, time.Time{}
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, 0, time.Time{}
	}

	proc := fmt.Sprintf("/proc/%d/", pid)
	comm, err := os.ReadFile(proc + "comm")
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(comm)), "cloud-hyperviso") {
		return 0, 0, time.Time{} // Process gone or PID reused.
	}

	status, err := os.ReadFile(proc + "status")
	if err != nil {
		return 0, 0, time.Time{}
	}
	stat, err := os.ReadFile(proc + "stat")
	if err != nil {
		return 0, 0, time.Time{}
	}
	return parseRSS(string(status)), parseCPUTicks(string(stat)), time.Now()
}

// parseRSS returns VmRSS from /proc/<pid>/status in bytes.
func parseRSS(status string) int64 {
	for _, line := range strings.Split(status, "\n") {
		value, ok := strings.CutPrefix(line, "VmRSS:")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			return 0
		}
		kb, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return 0
		}
		return kb * 1024
	}
	return 0
}

// parseCPUTicks returns utime+stime from /proc/<pid>/stat. The command name in
// parentheses may contain spaces, so fields are counted after the last ')'.
func parseCPUTicks(stat string) uint64 {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return 0
	}
	// Fields after ")": state(3) ppid(4) … utime(14) stime(15); index 0 is field 3.
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 13 {
		return 0
	}
	utime, err1 := strconv.ParseUint(fields[11], 10, 64)
	stime, err2 := strconv.ParseUint(fields[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0
	}
	return utime + stime
}

// CPUPercent returns the CPU usage between two samples as percent of all vCPUs
// (100% = all vCPUs fully busy). It returns -1 if it cannot be computed.
func CPUPercent(prev, cur Resources) float64 {
	if prev.SampledAt.IsZero() || cur.SampledAt.IsZero() || cur.CPUs <= 0 || cur.CPUTicks < prev.CPUTicks {
		return -1
	}
	seconds := cur.SampledAt.Sub(prev.SampledAt).Seconds()
	if seconds <= 0 {
		return -1
	}
	used := float64(cur.CPUTicks-prev.CPUTicks) / ClockTicks
	return min(used/seconds/float64(cur.CPUs)*100, 100)
}

// gpuList formats PCI addresses for PendingChanges, "none" if there are none.
func gpuList(addresses []string) string {
	if len(addresses) == 0 {
		return "none"
	}
	return strings.Join(addresses, ", ")
}

// GPUAutomatic reports that kastl start picks the GPU of the VM: the project needs one
// (vm.gpu) and the local override pins none (vm.gpus).
func (r Resources) GPUAutomatic() bool {
	return r.GPUNeeded && len(r.ConfiguredGPUs) == 0
}

// repoDataDiskGrowth returns the size of the data disk and dataDisk (vm.dataDisk of the
// repository config, rounded down to whole blocks) if that is larger, else zeros.
func repoDataDiskGrowth(paths state.Paths, dataDisk string) (from, to int64) {
	size, err := config.ParseSize(dataDisk)
	if err != nil {
		return 0, 0 // Unset or invalid: the start reports it.
	}
	current, err := paths.DataDiskSize()
	if err != nil {
		return 0, 0 // No data disk yet: it is created with that size.
	}
	size = state.AlignDiskSize(size)
	if size <= current {
		return 0, 0
	}
	return current, size
}

// EgressSettings are the outbound settings that apply on start, as comparable text.
type EgressSettings struct {
	// Internet is "off", "on" or the host lists ("only …").
	Internet string
	// Credentials are the credentials as the daemon gets them (hosts, sources).
	Credentials string
	// HostPorts are the ports of network.hostPorts.
	HostPorts string
}

// runningEgress returns the outbound settings the VM was started with.
func runningEgress(spec daemon.Spec) EgressSettings {
	var settings EgressSettings
	var credentials []egress.Credential
	var hosts [][]string
	if spec.Egress != nil {
		credentials, hosts = spec.Egress.Credentials, spec.Egress.Hosts
	}
	settings.Internet = internetSetting(spec.VM.PasstSocket != "" || spec.Egress != nil, hosts)
	settings.Credentials = credentialsSetting(credentials, spec.Credentials)
	settings.HostPorts = portsSetting(spec.HostPorts)
	return settings
}

// configuredEgress returns the outbound settings cfg starts a VM with (as kastl start
// builds the daemon spec: credentials only with the egress proxy).
func configuredEgress(cfg *config.Config) EgressSettings {
	var settings EgressSettings
	var credentials []egress.Credential
	var sources []daemon.CredentialSource
	if cfg.ProxyMode() {
		for _, credential := range cfg.Credentials {
			credentials = append(credentials, egress.CredentialFromConfig(credential))
			source, ok := daemon.CredentialSourceFromConfig(credential)
			if ok {
				sources = append(sources, source)
			}
		}
	}
	settings.Internet = internetSetting(cfg.Network.InternetEnabled(), cfg.Network.InternetHosts)
	settings.Credentials = credentialsSetting(credentials, sources)
	settings.HostPorts = portsSetting(cfg.Network.HostPorts)
	return settings
}

// internetSetting describes network.internet.
func internetSetting(enabled bool, hosts [][]string) string {
	switch {
	case !enabled:
		return "off"
	case len(hosts) == 0:
		return "on"
	default:
		return fmt.Sprintf("only %q", hosts)
	}
}

// credentialsSetting describes the credentials the egress proxy and the daemon get.
func credentialsSetting(credentials []egress.Credential, sources []daemon.CredentialSource) string {
	var parts []string
	for _, credential := range credentials {
		parts = append(parts, fmt.Sprintf("%s %s %q %q %t %t", credential.Name, credential.Service,
			credential.Hosts, credential.Headers, credential.Login, credential.Registry))
	}
	for _, source := range sources {
		parts = append(parts, fmt.Sprintf("%s %q %q %s", source.Name, source.File, source.Command, source.Refresh))
	}
	return strings.Join(parts, "\n")
}

// portsSetting describes network.hostPorts.
func portsSetting(ports []int) string {
	return fmt.Sprint(ports)
}
