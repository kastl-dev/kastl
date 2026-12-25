package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// overrideDir is the directory below the user config directory holding the local overrides.
const overrideDir = "kastl/vms"

// Override holds host-local settings of one VM that take precedence over the repository
// config, e.g. more CPUs on a bigger machine. It lives outside the repository
// ($XDG_CONFIG_HOME/kastl/vms/<vm-id>.yaml), so neither the VM nor a commit can create or
// change it. Resources, ports and the environment can be overridden, and mounts (also of
// host directories outside the project) added; build and run settings stay with the project.
type Override struct {
	VM      OverrideVM        `yaml:"vm"`
	SSH     OverrideSSH       `yaml:"ssh"`
	Network OverrideNetwork   `yaml:"network"`
	Env     map[string]string `yaml:"env"`
	// Mounts are added to the mounts of the repository config. Their sources are absolute
	// host directories (or start with ~/) and may lie outside the project (Mount.Host).
	Mounts []Mount `yaml:"mounts"`
	// Credentials are secrets of the host the VM uses without seeing them (see Credential),
	// by name. Host-only: a commit must never decide where a secret is sent.
	Credentials map[string]Credential `yaml:"credentials"`
}

// OverrideVM holds the overridable VM resources. Zero values keep the repository setting.
type OverrideVM struct {
	CPUs     int    `yaml:"cpus"`
	Memory   string `yaml:"memory"`
	RootDisk string `yaml:"rootDisk"`
	DataDisk string `yaml:"dataDisk"`
	// GPUs are the PCI addresses of host GPUs passed through to the VM (see 'kastl gpu list'),
	// e.g. "01:00.0" or "0000:01:00.0". Host-only: the repository config can only declare
	// vm.gpu (the need), never a device. Without them, kastl start picks a free GPU for vm.gpu.
	GPUs []string `yaml:"gpus"`
}

// OverrideSSH holds the overridable SSH settings. Zero keeps the repository setting.
type OverrideSSH struct {
	Port int `yaml:"port"`
}

// OverrideNetwork holds additional network settings.
type OverrideNetwork struct {
	// ForwardPorts are forwarded in addition to the ports of the repository config
	// (ports or inclusive ranges like "3000-3010").
	ForwardPorts Ports `yaml:"forwardPorts"`
	// AllowPrivate lists destinations the guest may reach with network.internet although
	// they are blocked otherwise (private, VPN, loopback, link-local, non-internet routes of
	// the host): IP addresses, CIDR prefixes or host names (resolved on the host at start,
	// e.g. an internal server behind a VPN).
	AllowPrivate []string `yaml:"allowPrivate"`
	// Internet restricts the internet further: false turns it off, a list of host patterns
	// allows only hosts that are also allowed by the list of the repository config (if
	// any). true changes nothing.
	Internet *Internet `yaml:"internet"`
	// HostPorts are ports on the host's loopback the VM reaches at host.kastl.internal,
	// e.g. a local LLM server (ports or inclusive ranges).
	HostPorts Ports `yaml:"hostPorts"`
}

// parseAllowPrivate parses network.allowPrivate into prefixes and host names. Entries are
// IP addresses or CIDR prefixes (IPv4-mapped IPv6 ones become IPv4, as the kernel sends them
// as IPv4), or host names, resolved on the host when the VM starts (lower case, without a
// trailing dot). Prefixes
// must not be wider than /8 (IPv4) or /16 (IPv6), so a single entry cannot open everything;
// NAT64 prefixes count as the IPv4 networks they carry (see checkIPv4Translation).
// Public addresses are allowed: the host's own addresses and its non-internet routes (e.g.
// a LAN with global IPv6 addresses) are blocked too.
func parseAllowPrivate(entries []string) ([]netip.Prefix, []string, error) {
	var (
		prefixes []netip.Prefix
		hosts    []string
	)
	for i, entry := range entries {
		field := fmt.Sprintf("network.allowPrivate[%d]", i)
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			addr, addrErr := netip.ParseAddr(entry)
			if addrErr != nil {
				// A fully qualified name may end with a dot.
				host := strings.ToLower(strings.TrimSuffix(entry, "."))
				if !strings.ContainsAny(entry, "/:") && validHostName(host) {
					if !slices.Contains(hosts, host) {
						hosts = append(hosts, host)
					}
					continue
				}
				return nil, nil, fmt.Errorf("%s: %q is neither an IP address, a CIDR prefix nor a host name", field, entry)
			}
			if addr.Zone() != "" {
				return nil, nil, fmt.Errorf("%s: %q: zones are not supported", field, entry)
			}
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		if prefix.Addr().Is4In6() {
			if prefix.Bits() < 96 {
				return nil, nil, fmt.Errorf("%s: %q is not an IPv4-mapped prefix", field, entry)
			}
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		err = checkIPv4Translation(prefix)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %q %w", field, entry, err)
		}
		minBits := 8
		if prefix.Addr().Is6() {
			minBits = 16
		}
		if prefix.Bits() < minBits {
			return nil, nil, fmt.Errorf("%s: %q is too wide (at most /%d)", field, entry, minBits)
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return prefixes, hosts, nil
}

// ipv4TranslationPrefixes returns the IPv6 ranges that reach IPv4 destinations through the
// filter of the passt namespace (vmnet.BlockedPrefixes blocks the private IPv4 networks also
// in their NAT64 form): IPv4-mapped addresses, which the kernel sends as IPv4, the
// well-known NAT64 prefix (RFC 6052) and the local-use NAT64 range (RFC 8215). An
// exception for such a range would re-open all blocked IPv4 networks, as exceptions precede
// the blocked ranges. Other IPv4-embedding ranges (6to4 2002::/16, Teredo 2001::/32,
// IPv4-compatible ::/96) are not blocked, and their relays live on the internet.
func ipv4TranslationPrefixes() []netip.Prefix {
	return []netip.Prefix{
		netip.MustParsePrefix("::ffff:0:0/96"),
		netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
	}
}

// minNAT64Bits is the narrowest an exception inside a NAT64 range may be: 96 bits of prefix
// plus 8 of the IPv4 address (an IPv4 /8, like the IPv4 limit). In the local-use range, where
// the network chooses the prefix length (/48 to /96), it fixes at least as many IPv4 bits.
const minNAT64Bits = 96 + 8

// checkIPv4Translation rejects an IPv6 prefix that contains an IPv4 translation range (see
// ipv4TranslationPrefixes) or lies in a NAT64 range and is wider than an IPv4 /8 there. The
// error completes "<entry> …".
func checkIPv4Translation(prefix netip.Prefix) error {
	if !prefix.Addr().Is6() {
		return nil
	}
	for _, translation := range ipv4TranslationPrefixes() {
		if !prefix.Overlaps(translation) {
			continue
		}
		if prefix.Bits() <= translation.Bits() {
			return fmt.Errorf("contains the IPv4 translation range %s, which would open the blocked IPv4 networks", translation)
		}
		if prefix.Bits() < minNAT64Bits {
			return fmt.Errorf("is too wide: in the NAT64 range %s it is wider than an IPv4 /8 (at most /%d)", translation, minNAT64Bits)
		}
	}
	return nil
}

// validHostName reports whether name is a DNS host name: labels of 1-63 letters, digits
// and inner hyphens separated by dots, at most 253 characters, and a last label that is not
// numeric (that would be a mistyped IPv4 address). No wildcards, no trailing dot.
func validHostName(name string) bool {
	if name == "" || len(name) > 253 {
		return false
	}
	labels := strings.Split(name, ".")
	for _, label := range labels {
		if !hostLabelRe.MatchString(label) {
			return false
		}
	}
	return !numericRe.MatchString(labels[len(labels)-1])
}

// hostLabelRe matches one label of a host name.
var hostLabelRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// numericRe matches a string of digits.
var numericRe = regexp.MustCompile(`^[0-9]+$`)

// OverrideExt is the file extension of local overrides.
const OverrideExt = ".yaml"

// OverrideDir returns the directory holding the local overrides of all VMs.
func OverrideDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve config directory: %w", err)
	}
	return filepath.Join(dir, overrideDir), nil
}

// OverridePath returns the path of the local override of the VM with the given ID.
func OverridePath(vmID string) (string, error) {
	err := ValidateName(vmID)
	if err != nil {
		return "", err
	}
	dir, err := OverrideDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, vmID+OverrideExt), nil
}

// LoadOverride reads the local override of the VM with the given ID. It returns a nil
// override and no error if the VM has none or it sets nothing. The path is returned in
// any case for messages.
func LoadOverride(vmID string) (*Override, string, error) {
	path, err := OverridePath(vmID)
	if err != nil {
		return nil, "", err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, path, nil
	}
	if err != nil {
		return nil, path, fmt.Errorf("read local override %s: %w", path, err)
	}
	override, err := ParseOverride(data)
	if err != nil {
		return nil, path, fmt.Errorf("local override %s: %w", path, err)
	}
	if len(override.Summary()) == 0 {
		return nil, path, nil // E.g. the untouched template of 'kastl config edit'.
	}
	return override, path, nil
}

// OverrideOwnerExt is the extension of the file next to a local override that records the
// project folder the override belongs to.
const OverrideOwnerExt = ".workspace"

// OverrideOwnerPath returns the path of the file recording the project folder of the
// local override of the VM with the given ID.
func OverrideOwnerPath(vmID string) (string, error) {
	path, err := OverridePath(vmID)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(path, OverrideExt) + OverrideOwnerExt, nil
}

// OverrideOwner returns the project folder recorded for the local override of the VM with
// the given ID, or "" if none is recorded.
func OverrideOwner(vmID string) (string, error) {
	path, err := OverrideOwnerPath(vmID)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read owner of local override %s: %w", path, err)
	}
	// Only the newline BindOverride writes: a project folder may end in whitespace.
	return strings.TrimSuffix(string(data), "\n"), nil
}

// BindOverride records workspace (canonical) as the project folder of the local override
// of the VM with the given ID.
func BindOverride(vmID, workspace string) error {
	path, err := OverrideOwnerPath(vmID)
	if err != nil {
		return err
	}
	owner, err := OverrideOwner(vmID)
	if err == nil && owner != "" && sameDir(owner, workspace) {
		return nil // Recorded already, e.g. by a concurrent kastl command.
	}
	err = os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	// A unique temporary file: kastl commands of the same VM may record it concurrently.
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary file for %s: %w", path, err)
	}
	_, err = tmp.WriteString(workspace + "\n")
	err = errors.Join(err, tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name()) // Best effort; the error is reported.
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// sameDir reports whether a and b name the same directory, also through symlinks (like
// state.CanonicalWorkspace, which config cannot import).
func sameDir(a, b string) bool {
	canonical := func(dir string) string {
		resolved, err := filepath.EvalSymlinks(filepath.Clean(dir))
		if err != nil {
			return filepath.Clean(dir)
		}
		return resolved
	}
	return canonical(a) == canonical(b)
}

// ErrOverrideUnbound reports a local override that records no project folder and whose
// VM is not bound to the project either: it may be left over from a destroyed VM of
// another project with the same name.
var ErrOverrideUnbound = errors.New("local override is not bound to this project")

// LoadBoundOverride is LoadOverride for the project in workspace (canonical). A VM ID is
// reused after 'kastl destroy', also by another project with the same name; its override
// must not follow (it may hold environment secrets and ports). An override therefore
// applies only to the project recorded next to it (see BindOverride). One without a record
// (written by hand) applies if bound is set, i.e. the VM is still bound to workspace; the
// caller should then record it.
func LoadBoundOverride(vmID, workspace string, bound bool) (*Override, string, error) {
	override, path, err := LoadOverride(vmID)
	if err != nil || override == nil {
		return override, path, err
	}
	owner, err := OverrideOwner(vmID)
	if err != nil {
		return nil, path, err
	}
	switch {
	case owner != "" && sameDir(owner, workspace), owner == "" && bound:
		return override, path, nil
	case owner == "":
		return nil, path, fmt.Errorf("%w: %s may be left over from a destroyed VM; check it and run "+
			"'kastl config edit' to use it for %s", ErrOverrideUnbound, path, workspace)
	default:
		return nil, path, fmt.Errorf("%w: %s belongs to the project %s; run 'kastl config edit' to use it for %s",
			ErrOverrideUnbound, path, owner, workspace)
	}
}

// ParseOverride decodes and validates override YAML. Unknown keys are rejected, so a
// setting that cannot be overridden (e.g. build) is reported instead of silently ignored.
// An empty document yields an empty override.
func ParseOverride(data []byte) (*Override, error) {
	var o Override
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err := dec.Decode(&o)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, untrusted(fmt.Errorf("decode yaml: %w", err))
	}

	if o.VM.CPUs < 0 {
		return nil, fmt.Errorf("vm.cpus must be positive, got %d", o.VM.CPUs)
	}
	sizes := map[string]string{"vm.memory": o.VM.Memory, "vm.rootDisk": o.VM.RootDisk, "vm.dataDisk": o.VM.DataDisk}
	for field, value := range sizes {
		if value == "" {
			continue
		}
		_, err = ParseSize(value)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
	}
	err = validateEnv("env", o.Env)
	if err != nil {
		return nil, err
	}
	for i, address := range o.VM.GPUs {
		o.VM.GPUs[i], err = ParsePCIAddress(address)
		if err != nil {
			return nil, fmt.Errorf("vm.gpus[%d]: %w", i, err)
		}
		if slices.Contains(o.VM.GPUs[:i], o.VM.GPUs[i]) {
			return nil, fmt.Errorf("vm.gpus[%d]: %s listed twice", i, o.VM.GPUs[i])
		}
	}
	_, _, err = parseAllowPrivate(o.Network.AllowPrivate)
	if err != nil {
		return nil, err
	}
	err = validateInternet("network.internet", o.Network.Internet)
	if err != nil {
		return nil, err
	}
	err = validateHostPorts(o.Network.HostPorts)
	if err != nil {
		return nil, err
	}
	if len(o.Credentials) > MaxCredentials {
		return nil, fmt.Errorf("credentials: more than %d", MaxCredentials)
	}
	envOwner := map[string]string{}
	logins := map[string]string{} // the credentials with a subscription login by service
	for _, name := range slices.Sorted(maps.Keys(o.Credentials)) {
		credential := o.Credentials[name]
		credential.Name = name
		credential.File, err = expandHome(credential.File)
		if err != nil {
			return nil, fmt.Errorf("credentials.%s.file: %w", name, err)
		}
		resolved := credential.Resolved()
		err = validateCredential(resolved)
		if err != nil {
			return nil, err
		}
		if resolved.Login() {
			// One login per service and VM: its logins share the placeholders and the guest
			// holds one credentials file (~/.claude/.credentials.json, ~/.codex/auth.json).
			other, taken := logins[resolved.Service]
			if taken {
				return nil, fmt.Errorf("credentials.%s: only one credential may use service %s (credentials.%s does)",
					name, resolved.Service, other)
			}
			logins[resolved.Service] = name
		}
		for _, env := range resolved.Env {
			other, taken := envOwner[env]
			if taken {
				return nil, fmt.Errorf("credentials.%s.env: %s is set by credentials.%s too", name, env, other)
			}
			envOwner[env] = name
		}
		o.Credentials[name] = credential
	}

	for i := range o.Mounts {
		o.Mounts[i].Host = true
		o.Mounts[i].Source, err = expandHome(o.Mounts[i].Source)
		if err != nil {
			return nil, fmt.Errorf("mounts[%d].source: %w", i, err)
		}
	}
	err = validateMounts(o.Mounts)
	if err != nil {
		return nil, err
	}
	return &o, nil
}

// expandHome replaces a leading ~ or ~/ in path with the home directory of the host user.
func expandHome(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expand %q: %w", path, err)
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~")), nil
}

// Apply returns a copy of cfg with the override applied. The result is validated like a
// repository config, so e.g. a forwarded port colliding with ssh.port is reported.
// cfg is not modified.
func (o *Override) Apply(cfg *Config) (*Config, error) {
	out := *cfg
	out.Network.ForwardPorts = slices.Clone(cfg.Network.ForwardPorts)
	out.Env = maps.Clone(cfg.Env)
	out.Mounts = append(slices.Clone(cfg.Mounts), o.Mounts...)

	if o.VM.CPUs != 0 {
		out.VM.CPUs = o.VM.CPUs
	}
	if o.VM.Memory != "" {
		out.VM.Memory = o.VM.Memory
	}
	if o.VM.RootDisk != "" {
		out.VM.RootDisk = o.VM.RootDisk
	}
	if o.VM.DataDisk != "" {
		out.VM.DataDisk = o.VM.DataDisk
	}
	out.VM.GPUs = slices.Clone(o.VM.GPUs)
	if o.SSH.Port != 0 {
		out.SSH.Port = o.SSH.Port
	}
	for _, port := range o.Network.ForwardPorts {
		if !slices.Contains(out.Network.ForwardPorts, port) {
			out.Network.ForwardPorts = append(out.Network.ForwardPorts, port)
		}
	}
	allow, hosts, err := parseAllowPrivate(o.Network.AllowPrivate)
	if err != nil {
		return nil, err
	}
	// Added to those of the repository config, without duplicates.
	out.Network.AllowPrivate = slices.Clone(cfg.Network.AllowPrivate)
	for _, prefix := range allow {
		if !slices.Contains(out.Network.AllowPrivate, prefix) {
			out.Network.AllowPrivate = append(out.Network.AllowPrivate, prefix)
		}
	}
	out.Network.AllowHosts = slices.Clone(cfg.Network.AllowHosts)
	for _, host := range hosts {
		if !slices.Contains(out.Network.AllowHosts, host) {
			out.Network.AllowHosts = append(out.Network.AllowHosts, host)
		}
	}
	if len(o.Env) > 0 && out.Env == nil {
		out.Env = make(map[string]string, len(o.Env))
	}
	maps.Copy(out.Env, o.Env)

	out.Network.InternetHosts = slices.Clone(cfg.Network.InternetHosts)
	if o.Network.Internet != nil {
		switch {
		case !o.Network.Internet.Enabled:
			out.Network.Internet = &Internet{}
		case o.Network.Internet.Hosts != nil:
			out.Network.InternetHosts = append(out.Network.InternetHosts, slices.Clone(o.Network.Internet.Hosts))
		}
	}
	out.Network.HostPorts = slices.Clone(o.Network.HostPorts)
	out.Credentials = nil
	for _, name := range slices.Sorted(maps.Keys(o.Credentials)) {
		credential := o.Credentials[name]
		credential.Name = name
		out.Credentials = append(out.Credentials, credential.Resolved())
	}
	for _, credential := range out.Credentials {
		for _, env := range credential.Env {
			// Only the override's own env: a value from the repo config (untrusted, a commit
			// could add it) must not block the override; the placeholder wins over it.
			_, set := o.Env[env]
			if set {
				return nil, fmt.Errorf("credentials.%s.env: %s is also set in env of the override; remove it there", credential.Name, env)
			}
		}
	}

	err = out.validate()
	if err != nil {
		return nil, untrusted(err) // The repository part of the config is untrusted.
	}
	return &out, nil
}

// Summary describes the overridden settings briefly, e.g. ["cpus 8", "memory 16G", "+ports 3000"].
// It is empty for an empty override.
func (o *Override) Summary() []string {
	var parts []string
	if o.VM.CPUs != 0 {
		parts = append(parts, "cpus "+strconv.Itoa(o.VM.CPUs))
	}
	if o.VM.Memory != "" {
		parts = append(parts, "memory "+o.VM.Memory)
	}
	if o.VM.RootDisk != "" {
		parts = append(parts, "rootDisk "+o.VM.RootDisk)
	}
	if o.VM.DataDisk != "" {
		parts = append(parts, "dataDisk "+o.VM.DataDisk)
	}
	if len(o.VM.GPUs) > 0 {
		parts = append(parts, "gpus "+strings.Join(o.VM.GPUs, ", "))
	}
	if o.SSH.Port != 0 {
		parts = append(parts, "ssh port "+strconv.Itoa(o.SSH.Port))
	}
	if len(o.Network.ForwardPorts) > 0 {
		parts = append(parts, "+ports "+FormatPorts(o.Network.ForwardPorts))
	}
	if len(o.Network.AllowPrivate) > 0 {
		parts = append(parts, "+allowPrivate "+strings.Join(o.Network.AllowPrivate, ", "))
	}
	if o.Network.Internet != nil {
		switch {
		case !o.Network.Internet.Enabled:
			parts = append(parts, "internet off")
		case o.Network.Internet.Hosts != nil:
			parts = append(parts, "internet only "+strings.Join(o.Network.Internet.Hosts, ", "))
		}
	}
	if len(o.Network.HostPorts) > 0 {
		parts = append(parts, "hostPorts "+FormatPorts(o.Network.HostPorts))
	}
	if len(o.Credentials) > 0 {
		parts = append(parts, "credentials "+strings.Join(slices.Sorted(maps.Keys(o.Credentials)), ", "))
	}
	if len(o.Env) > 0 {
		parts = append(parts, "+env "+strings.Join(slices.Sorted(maps.Keys(o.Env)), ", "))
	}
	if len(o.Mounts) > 0 {
		mounts := make([]string, 0, len(o.Mounts))
		for _, m := range o.Mounts {
			mounts = append(mounts, m.Source)
		}
		parts = append(parts, "+mounts "+strings.Join(mounts, ", "))
	}
	return parts
}

// LoadEffective loads the repository config of the workspace and applies the local
// override of the VM. It returns the effective config, the override (nil if none) and
// the override path. If only the override is invalid, the repository config is returned
// together with the error, so callers that do not depend on the override can continue.
// workspaceDir must be the project the VM is bound to (an override without a recorded
// owner applies, see LoadBoundOverride).
func LoadEffective(workspaceDir, vmID string) (*Config, *Override, string, error) {
	cfg, err := Load(workspaceDir)
	if err != nil {
		return nil, nil, "", err
	}
	override, path, err := LoadBoundOverride(vmID, workspaceDir, true)
	if err != nil || override == nil {
		return cfg, nil, path, err
	}
	effective, err := override.Apply(cfg)
	if err != nil {
		return cfg, nil, path, fmt.Errorf("local override %s: %w", path, err)
	}
	return effective, override, path, nil
}

// OverrideTemplate is written by 'kastl config edit' when a VM has no override yet.
const OverrideTemplate = `# Local settings of this VM. They take precedence over .kastl/config.yaml of the project
# and are never part of the repository. Remove the leading '#' to activate a setting.
# All options with explanations: https://kastl.dev/docs/override/

#vm:
#  cpus: 8
#  memory: 16G
#  rootDisk: 40G
#  dataDisk: 100G   # grows the data disk on the next start (never shrinks)
#  gpus: ["01:00.0"] # pin NVIDIA GPUs for vm.gpu (default: a free one on each start), see 'kastl gpu list'

#ssh:
#  port: 2299

#network:
#  internet: [github.com, "*.githubusercontent.com"] # only these hosts (false: no internet);
#                         # with a project list too, a host must be on both
#  forwardPorts: [3000, "9000-9010"]   # in addition to the project's ports (ranges inclusive)
#  hostPorts: [11434]     # ports on this computer's 127.0.0.1 the VM reaches at host.kastl.internal
#  allowPrivate:          # in addition to the project's: blocked destinations the VM may reach
#    - git.example.internal # host name (resolved on the host at start), IP address or
#    - 192.168.1.0/24       # CIDR prefix

#credentials:             # secrets the VM uses without ever holding them: it gets a placeholder,
#                         # kastl puts the secret into requests to the hosts on the way out
#  claude:
#    service: claude      # your Claude subscription: log in once with /login in claude
#  codex:
#    service: codex       # your ChatGPT plan for Codex: log in once with codex login
#  github:
#    service: github      # GH_TOKEN/GITHUB_TOKEN for gh, git and the API; default: gh auth token
#  openai:
#    service: openai      # OPENAI_API_KEY
#    command: [pass, show, openai] # any command printing the secret (no shell), or
#    # file: ~/.config/openai-key  # a file holding it
#  gitea:
#    service: gitea       # GITEA_TOKEN + GITEA_INSTANCE_URL (tea), podman/docker login
#    hosts: [git.example.com]
#    file: ~/.secrets/gitea-token
#    # registry: false    # no podman/docker login (any credential: registry: true)
#    # username: me       # user name of registry logins (default kastl)
#  internal-api:          # any other service
#    hosts: [api.example.com]
#    env: [EXAMPLE_TOKEN]
#    headers: [Private-Token] # besides Authorization and X-Api-Key
#    file: ~/.secrets/example
#    refresh: 10m         # read again this often (default: command 1h, file 1m)

#env:
#  GOMAXPROCS: "8"       # merged with the project's env, these values win

#mounts:                  # in addition to the project's mounts; host directories anywhere
#  - source: ~/datasets   # absolute or ~/, must exist; not the project folder or above it
#    target: /data        # absolute, or relative to the repository in the VM
#    readonly: true       # default; writable sources must not contain a git repository
`
