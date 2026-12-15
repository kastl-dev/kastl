// Package config loads and validates the kastl VM configuration from .kastl/config.yaml.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"hash/fnv"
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

const (
	// Dir is the directory relative to the workspace root holding the kastl configuration.
	Dir = ".kastl"
	// File is the config file path relative to the workspace root.
	File = Dir + "/config.yaml"

	// DefaultCPUs is the default number of virtual CPUs.
	DefaultCPUs = 2
	// DefaultMemory is the default guest memory size.
	DefaultMemory = "4G"
	// DefaultRootDisk is the default size of the (sparse) root disk.
	DefaultRootDisk = "20G"
	// DefaultDataDisk is the default size of the (sparse) persistent data disk.
	DefaultDataDisk = "50G"
	// DefaultContainerfile is the default Containerfile name relative to Dir.
	DefaultContainerfile = "Containerfile"

	// sshPortBase and sshPortRange define the range for derived SSH ports.
	sshPortBase  = 2200
	sshPortRange = 800
)

// nameRe restricts VM names to a valid path component of an OCI image repository name
// (the images are named localhost/kastl-<name>, see image.Repository): lowercase letters and
// digits, separated by '.', '_', '__' or one or more '-'. Such names are also safe as file
// names and SSH host aliases.
var nameRe = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)

// maxNameLength bounds VM names and IDs well below the file name and image name limits.
const maxNameLength = 128

// userRe restricts guest login users to portable POSIX user names. The user ends up in
// the generated ssh_config, so whitespace or newlines would allow injecting directives
// such as ProxyCommand, which ssh executes on the host.
var userRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]{0,31}$`)

// Config is the parsed .kastl/config.yaml of a workspace.
type Config struct {
	Name    string            `yaml:"name"`
	Build   Build             `yaml:"build"`
	VM      VM                `yaml:"vm"`
	SSH     SSH               `yaml:"ssh"`
	Network Network           `yaml:"network"`
	Env     map[string]string `yaml:"env"`
	Run     Run               `yaml:"run"`
	// Mounts share workspace subdirectories into the VM via virtiofs.
	Mounts []Mount `yaml:"mounts"`
	// Credentials are secrets of the host the VM uses through the egress proxy without
	// seeing them, sorted by name (local override only, see Credential).
	Credentials []Credential `yaml:"-"`
}

// Run configures commands executed inside the VM, in the repository directory.
// There are intentionally no host-side commands: the config is part of the repository,
// which is synced back from the VM, so host commands would allow escaping the VM.
type Run struct {
	// OnCreate runs once after the repository has been copied into a new VM.
	OnCreate Command `yaml:"onCreate"`
	// OnStart runs on every 'kastl start'.
	OnStart Command `yaml:"onStart"`
}

// Build configures how the VM root filesystem image is built.
type Build struct {
	// Containerfile is relative to the .kastl directory.
	Containerfile string `yaml:"containerfile"`
	// Context is relative to the .kastl directory. Defaults to the .kastl directory.
	Context string `yaml:"context"`
}

// VM configures the virtual machine resources.
type VM struct {
	CPUs     int    `yaml:"cpus"`
	Memory   string `yaml:"memory"`
	RootDisk string `yaml:"rootDisk"`
	DataDisk string `yaml:"dataDisk"`
	// Kernel is an optional uncompressed vmlinux relative to the workspace root.
	// Empty selects the default kernel.
	Kernel string `yaml:"kernel"`
	// Nested exposes hardware virtualization (VMX/SVM) to the guest, so it can run VMs
	// itself (/dev/kvm in the guest). Requires nested KVM on the host.
	Nested bool `yaml:"nested"`
	// GPU declares that the project needs an NVIDIA GPU. It assigns no device: which GPU a VM
	// gets is decided on the host only (GPUs, from the local override), never by the
	// repository config, which comes back from the VM.
	GPU bool `yaml:"gpu"`
	// GPUs are the PCI addresses of the host GPUs passed through to the VM (normalized, e.g.
	// 0000:01:00.0). Only the local override sets them (OverrideVM.GPUs).
	GPUs []string `yaml:"-"`
}

// SSH configures SSH access to the VM.
type SSH struct {
	// Port is the host port on 127.0.0.1. Zero derives a stable port from the name.
	Port int `yaml:"port"`
	// User is the guest login user. Empty uses the image USER.
	User string `yaml:"user"`
}

// Network configures guest networking.
type Network struct {
	// Internet enables outbound network access (default true), or restricts it to a list of
	// host patterns.
	Internet *Internet `yaml:"internet"`
	// InternetHosts are the host lists that restrict the internet: the one of the
	// repository config and the one of the local override. A host must match every list
	// (filled by Parse and Override.Apply). Empty: the whole internet.
	InternetHosts [][]string `yaml:"-"`
	// HostPorts are ports on the host's loopback the VM reaches at host.kastl.internal
	// (local override only).
	HostPorts Ports `yaml:"-"`
	// ForwardPorts are guest ports made available on 127.0.0.1 of the host (entries are
	// ports or inclusive ranges like "3000-3010", expanded).
	ForwardPorts Ports `yaml:"forwardPorts"`
	// Allow lists destinations the guest may reach although they are blocked otherwise
	// (private, VPN, loopback, link-local, non-internet routes of the host): IP addresses,
	// CIDR prefixes or host names (resolved on the host at start), e.g. an internal Git
	// server behind a VPN. The local override can add more. Parsed into AllowPrivate and
	// AllowHosts.
	Allow []string `yaml:"allowPrivate"`
	// AllowPrivate are the prefixes and AllowHosts the host names of Allow, of the
	// repository config and the local override (filled by Parse and Override.Apply).
	AllowPrivate []netip.Prefix `yaml:"-"`
	AllowHosts   []string       `yaml:"-"`
}

// InternetEnabled reports whether outbound network access is enabled.
func (n Network) InternetEnabled() bool {
	return n.Internet == nil || n.Internet.Enabled
}

// Load reads and parses the config of the workspace.
func Load(workspaceDir string) (*Config, error) {
	path := filepath.Join(workspaceDir, File)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes YAML config data, applies defaults and validates the result.
// Unknown keys are rejected to catch typos early.
//
// The config is untrusted: it is part of the repository, which is synced back from the VM.
// Therefore no host variables are substituted and all host paths must stay inside the workspace.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err := dec.Decode(&cfg)
	if err != nil && !errors.Is(err, io.EOF) {
		// The decoder quotes unknown keys and values verbatim.
		return nil, untrusted(fmt.Errorf("decode yaml: %w", err))
	}

	cfg.applyDefaults()

	err = cfg.validate()
	if err != nil {
		return nil, untrusted(err)
	}
	// Validated above, so parsing succeeds.
	cfg.Network.AllowPrivate, cfg.Network.AllowHosts, _ = parseAllowPrivate(cfg.Network.Allow)
	if cfg.Network.Internet != nil && cfg.Network.Internet.Hosts != nil {
		cfg.Network.InternetHosts = [][]string{slices.Clone(cfg.Network.Internet.Hosts)}
	}
	return &cfg, nil
}

// applyDefaults fills unset fields with their defaults.
func (c *Config) applyDefaults() {
	if c.Build.Containerfile == "" {
		c.Build.Containerfile = DefaultContainerfile
	}
	if c.VM.CPUs == 0 {
		c.VM.CPUs = DefaultCPUs
	}
	if c.VM.Memory == "" {
		c.VM.Memory = DefaultMemory
	}
	if c.VM.RootDisk == "" {
		c.VM.RootDisk = DefaultRootDisk
	}
	if c.VM.DataDisk == "" {
		c.VM.DataDisk = DefaultDataDisk
	}
}

// validate checks the config for invalid values.
func (c *Config) validate() error {
	if c.Name == "" {
		return errors.New("name is required")
	}
	err := ValidateName(c.Name)
	if err != nil {
		return err
	}
	// Leave room for the ID suffix of further clones (name-2, …), which must stay valid.
	if len(c.Name) > maxNameLength-len("-1000") {
		return fmt.Errorf("invalid name %q: longer than %d characters", c.Name, maxNameLength-len("-1000"))
	}
	if c.VM.CPUs < 1 {
		return fmt.Errorf("vm.cpus must be positive, got %d", c.VM.CPUs)
	}

	// Build inputs must stay inside the workspace, otherwise a Containerfile
	// could COPY arbitrary host files into the VM image.
	buildPaths := map[string]string{
		"build.containerfile": c.Build.Containerfile,
		"build.context":       c.Build.Context,
	}
	if c.VM.Kernel != "" && (filepath.IsAbs(c.VM.Kernel) || !filepath.IsLocal(c.VM.Kernel)) {
		return fmt.Errorf("vm.kernel: %q must be a relative path inside the workspace", c.VM.Kernel)
	}
	if inGitDir(c.VM.Kernel) {
		return fmt.Errorf("vm.kernel: %q must not be inside a .git directory", c.VM.Kernel)
	}
	for _, field := range slices.Sorted(maps.Keys(buildPaths)) {
		value := buildPaths[field]
		if value != "" && (filepath.IsAbs(value) || !filepath.IsLocal(filepath.Join(Dir, value))) {
			return fmt.Errorf("%s: %q must be a relative path inside the workspace", field, value)
		}
		// The host repository (config, hooks, other branches, credentials in remote URLs)
		// must not end up in the image. A context containing .git is fine: the image
		// build runs podman in a private mount namespace on an overlay of the context without
		// any .git, so neither COPY/ADD nor RUN --mount reach it, also not through symlinks
		// (see image.Build).
		if inGitDir(filepath.Join(Dir, value)) {
			return fmt.Errorf("%s: %q must not be inside a .git directory", field, value)
		}
	}

	sizes := map[string]string{
		"vm.memory":   c.VM.Memory,
		"vm.rootDisk": c.VM.RootDisk,
		"vm.dataDisk": c.VM.DataDisk,
	}
	for field, value := range sizes {
		_, err := ParseSize(value)
		if err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
	}

	// ssh.port 0 means: allocated automatically and stored per VM (see state.AllocatePort).
	if c.SSH.Port != 0 {
		err = validatePort("ssh.port", c.SSH.Port)
		if err != nil {
			return err
		}
	}
	if c.SSH.User != "" {
		err = ValidateUser(c.SSH.User)
		if err != nil {
			return fmt.Errorf("ssh.user: %w", err)
		}
	}

	err = validateEnv("env", c.Env)
	if err != nil {
		return err
	}

	_, _, err = parseAllowPrivate(c.Network.Allow)
	if err != nil {
		return err
	}
	err = validateInternet("network.internet", c.Network.Internet)
	if err != nil {
		return err
	}
	if len(c.Network.ForwardPorts) > MaxForwardPorts {
		return fmt.Errorf("network.forwardPorts: more than %d ports", MaxForwardPorts)
	}
	seen := make(map[int]bool, len(c.Network.ForwardPorts))
	for _, p := range c.Network.ForwardPorts {
		err = validatePort("network.forwardPorts", p)
		if err != nil {
			return err
		}
		if p == c.SSH.Port {
			return fmt.Errorf("network.forwardPorts: port %d conflicts with ssh.port", p)
		}
		if p == GuestSSHPort {
			return fmt.Errorf("network.forwardPorts: port %d is the guest sshd, use ssh.port instead", p)
		}
		if seen[p] {
			return fmt.Errorf("network.forwardPorts: duplicate port %d", p)
		}
		seen[p] = true
	}
	return validateMounts(c.Mounts)
}

// GuestSSHPort is the sshd port inside the guest. It is always forwarded (see ssh.port).
const GuestSSHPort = 22

// ValidateUser checks that user is a safe guest login user name.
func ValidateUser(user string) error {
	if !userRe.MatchString(user) {
		return fmt.Errorf("invalid user name %q: use up to 32 letters, digits, '_', '.' or '-', not starting with a digit, '.' or '-'", user)
	}
	return nil
}

// ValidateName checks that name is a valid VM name or ID (name, name-2, …). The name ends
// up in the image repository localhost/kastl-<name>, so podman must accept it.
func ValidateName(name string) error {
	if len(name) > maxNameLength {
		return fmt.Errorf("invalid name %q: longer than %d characters", name, maxNameLength)
	}
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid name %q: use lowercase letters and digits, separated by single '.' or '_', "+
			"'__' or '-' (it becomes the image name localhost/kastl-<name>)", name)
	}
	return nil
}

// envKeyRe matches portable environment variable names (POSIX shell variable names).
var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// validateEnv checks the environment variables of the guest. The agent writes them into a
// shell profile (quoted) and the sshd SetEnv line, so keys must be plain variable names.
// Values must not contain NUL, which no process environment can hold. Newlines are
// allowed: the profile quotes them and SetEnv skips such values.
func validateEnv(field string, env map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(env)) {
		if !envKeyRe.MatchString(key) {
			return fmt.Errorf("%s: invalid variable name %q: use letters, digits and '_', not starting with a digit", field, key)
		}
		if strings.ContainsRune(env[key], 0) {
			return fmt.Errorf("%s.%s: value must not contain NUL characters", field, key)
		}
	}
	return nil
}

// validatePort checks that p is a valid TCP port.
func validatePort(field string, p int) error {
	if p < 1 || p > 65535 {
		return fmt.Errorf("%s: invalid port %d", field, p)
	}
	return nil
}

// SSHPortRange returns the first and the end (exclusive) of the automatic SSH port range.
func SSHPortRange() (int, int) {
	return sshPortBase, sshPortBase + sshPortRange
}

// DerivePort returns the preferred SSH port for a VM ID (a stable hash in SSHPortRange).
// It is only the starting point of the allocation; collisions are resolved by state.AllocatePort.
func DerivePort(name string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name)) // Writing to a hash never fails.
	return sshPortBase + int(h.Sum32()%sshPortRange)
}

// ContainerfilePath returns the absolute path to the Containerfile.
// It fails if the path resolves (including symlinks) outside the workspace, into .git or
// into a writable mount (see notInWritableMount).
func (c *Config) ContainerfilePath(workspaceDir string) (string, error) {
	path, err := resolveInsideNoGit(workspaceDir, filepath.Join(workspaceDir, Dir, c.Build.Containerfile))
	if err != nil {
		return "", err
	}
	return path, c.notInWritableMount(workspaceDir, path)
}

// ContextPath returns the absolute path to the build context directory.
// It fails if the path resolves (including symlinks) outside the workspace, into .git or
// into a writable mount (see notInWritableMount). The context may contain .git (e.g. the
// workspace root); the image build hides it.
func (c *Config) ContextPath(workspaceDir string) (string, error) {
	path, err := resolveInsideNoGit(workspaceDir, filepath.Join(workspaceDir, Dir, c.Build.Context))
	if err != nil {
		return "", err
	}
	return path, c.notInWritableMount(workspaceDir, path)
}

// notInWritableMount fails if the resolved path is or lies in the source of a writable mount
// (repository or override): the VM could replace it, or a directory above it, with a symlink
// between this check and podman opening it (a rebuild runs while the VM does), and the
// image build would read whatever host directory the symlink names.
func (c *Config) notInWritableMount(workspaceDir, path string) error {
	for _, m := range c.Mounts {
		if m.IsReadOnly() {
			continue
		}
		source := m.Source
		if !m.Host {
			source = filepath.Join(workspaceDir, m.Source)
		}
		inside, err := isOrLiesIn(path, resolveExisting(source))
		if err != nil {
			return err
		}
		if inside {
			return untrusted(fmt.Errorf("%q lies in the writable mount source %q: the VM could replace it during the build", path, m.Source))
		}
	}
	return nil
}

// KernelPath returns the absolute path of the configured kernel or "" for the default kernel.
// It fails if the path resolves (including symlinks) outside the workspace or into .git.
func (c *Config) KernelPath(workspaceDir string) (string, error) {
	if c.VM.Kernel == "" {
		return "", nil
	}
	return resolveInsideNoGit(workspaceDir, filepath.Join(workspaceDir, c.VM.Kernel))
}

// inGitDir reports whether the relative path is or lies inside a .git directory
// (also of a nested repository) after lexical cleaning. Names are compared
// case-insensitively: on a case-insensitive filesystem (exFAT, NTFS, SMB, casefold
// directories) .GIT is the repository too.
func inGitDir(rel string) bool {
	return slices.ContainsFunc(strings.Split(filepath.Clean(rel), string(filepath.Separator)), isGitName)
}

// isGitName reports whether name is ".git" in any letter case.
func isGitName(name string) bool {
	return strings.EqualFold(name, ".git")
}

// resolveInsideNoGit is resolveInside that also rejects results in a .git directory, by
// name and by identity with the workspace's .git (see protectedAncestor).
func resolveInsideNoGit(root, path string) (string, error) {
	realPath, err := resolveInside(root, path)
	if err != nil {
		return "", err
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve workspace %q: %w", root, err)
	}
	rel, err := filepath.Rel(realRoot, realPath)
	if err != nil {
		return "", untrusted(fmt.Errorf("relate %q to the workspace: %w", realPath, err))
	}
	if inGitDir(rel) {
		return "", untrusted(fmt.Errorf("%q resolves to %q inside a .git directory", path, realPath))
	}
	protected, err := protectedAncestor(realPath, filepath.Join(realRoot, ".git"))
	if err != nil {
		return "", untrusted(err)
	}
	if protected != "" {
		return "", untrusted(fmt.Errorf("%q resolves to %q inside the workspace's .git directory", path, realPath))
	}
	return realPath, nil
}

// resolveInside resolves symlinks in path and ensures the result lies within root.
// Symlinks committed in the VM must not redirect build inputs to arbitrary host paths.
// Errors may contain the untrusted path and symlink target and are safe to print.
func resolveInside(root, path string) (string, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", untrusted(fmt.Errorf("resolve workspace %q: %w", root, err))
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", untrusted(fmt.Errorf("resolve %q: %w", path, err))
	}

	rel, err := filepath.Rel(realRoot, realPath)
	if err != nil || !filepath.IsLocal(rel) && rel != "." {
		return "", untrusted(fmt.Errorf("%q resolves to %q outside the workspace", path, realPath))
	}
	return realPath, nil
}

// sizeRe matches sizes like "512M", "8G", "1T" or plain byte counts.
var sizeRe = regexp.MustCompile(`^(\d+)([KMGT]?)$`)

// ParseSize parses a size such as "8G" into bytes. Suffixes are binary (K=1024).
func ParseSize(s string) (int64, error) {
	m := sizeRe.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(s)))
	if m == nil {
		return 0, fmt.Errorf("invalid size %q, expected e.g. 512M, 8G", s)
	}

	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", s, err)
	}

	shift := map[string]uint{"": 0, "K": 10, "M": 20, "G": 30, "T": 40}[m[2]]
	if n > (1<<62)>>shift {
		return 0, fmt.Errorf("size %q is too large", s)
	}
	n <<= shift
	if n == 0 {
		return 0, fmt.Errorf("size %q must be positive", s)
	}
	return n, nil
}

// FindWorkspace walks up from dir to find the directory containing the kastl config.
func FindWorkspace(dir string) (string, error) {
	for {
		_, err := os.Stat(filepath.Join(dir, File))
		if err == nil {
			return dir, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("check %s in %s: %w", File, dir, err)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not find %s in any parent directory", File)
		}
		dir = parent
	}
}
