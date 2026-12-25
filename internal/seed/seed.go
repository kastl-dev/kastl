// Package seed defines the configuration handed from the host to the guest agent
// via a small read-only block device, plus constants shared by both sides.
package seed

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	// Version is the seed format version. The agent rejects unknown versions.
	Version = 1

	// AgentLevel is the level of the guest agent kastl puts into images, recorded with each
	// root disk (state.ImageInfo): raised when the agent learns something an older one
	// would silently ignore in the seed, or a mode or endpoint the host relies on.
	AgentLevel = 7
	// EgressAgentLevel is the agent level that runs the egress proxy network (host lists,
	// credentials) and host ports.
	EgressAgentLevel = 2
	// RegistryAgentLevel is the agent level that writes registry logins (Seed.Registries).
	RegistryAgentLevel = 3
	// CopyAgentLevel is the agent level that receives files of 'kastl cp' (ReceiveArg).
	CopyAgentLevel = 4
	// MountAgentLevel is the agent level that mounts shares added while the VM runs
	// ('kastl mount', RuntimeMountDir).
	MountAgentLevel = 5
	// ClaudePlanAgentLevel is the agent level that writes the plan into the Claude login
	// (ClaudeLogin.SubscriptionType).
	ClaudePlanAgentLevel = 6
	// CodexAgentLevel is the agent level that writes the Codex login (Seed.Codex).
	CodexAgentLevel = 7
	// ReceiveArg is the argument that runs the agent binary as the receiver of 'kastl cp'
	// in an SSH session of the login user instead of as init.
	ReceiveArg = "receive"

	// RootSerial is the virtio-blk serial of the root disk.
	RootSerial = "kastl-root"
	// DataSerial is the virtio-blk serial of the persistent data disk.
	DataSerial = "kastl-data"
	// SeedSerial is the virtio-blk serial of the seed disk.
	SeedSerial = "kastl-seed"
	// GPUSerial is the virtio-blk serial of the read-only GPU bundle (squashfs with the signed
	// NVIDIA modules, firmware and driver userland), attached only to VMs with a GPU.
	GPUSerial = "kastl-gpu"
	// GPUMountPoint is where the agent mounts the GPU bundle: the path the NVIDIA Container
	// Toolkit uses, so CUDA images find the driver libraries in lib64/ through their
	// LD_LIBRARY_PATH.
	GPUMountPoint = "/usr/local/nvidia"

	// AgentPath is the location of the agent binary inside the guest.
	AgentPath = "/usr/local/sbin/kastl-agent"
	// LFSTransferPath is the location of the Git LFS SSH transfer server inside the guest.
	LFSTransferPath = "/usr/local/bin/git-lfs-transfer"
	// NoPushHelperPath is the git remote helper behind the origin remote of the guest
	// repository (URL kastl-vm::…): it explains that nothing is pushed from the VM.
	NoPushHelperPath = "/usr/local/bin/git-remote-kastl-vm"
	// E2fsckPath is the location of the static e2fsck the agent checks the disks with. Its
	// own name keeps it apart from an e2fsck of the image.
	E2fsckPath = "/usr/local/sbin/kastl-e2fsck"

	// ControlPort is the guest vsock port of the agent control API.
	ControlPort = 1
	// ForwardPortBase is added to a guest TCP port to derive its vsock port.
	ForwardPortBase = 1 << 16

	// Host vsock ports the agent connects to (guest-initiated: cloud-hypervisor connects them
	// to the host Unix socket <vsock socket>_<port>).
	//
	// EgressConnectPort takes the TCP connections of the guest in proxy mode: the agent
	// sends "CONNECT <ip>:<port>\n" (the original destination), then the stream.
	EgressConnectPort = 1000
	// EgressDNSPort answers DNS queries of the guest in proxy mode: messages with a 2-byte
	// length prefix, like DNS over TCP.
	EgressDNSPort = 1001
	// HostPortsPort connects to a port on the host's loopback (network.hostPorts): the agent
	// sends "PORT <port>\n", then the stream.
	HostPortsPort = 1002

	// GuestProxyAddress is the address of the guest in proxy mode (on its kastl0 interface,
	// GuestProxyPrefix); the agent answers DNS there. A documentation range (TEST-NET-1): the
	// proxy resolves names to real addresses, none of which can be the guest's own, except in
	// a nested kastl whose host has it (with a host list the proxy's DNS answers with a
	// stand-in then).
	GuestProxyAddress = "192.0.2.15"
	// GuestProxyPrefix and GuestProxyGateway are the network of kastl0 and its default route.
	GuestProxyPrefix  = "192.0.2.15/24"
	GuestProxyGateway = "192.0.2.1"
	// HostAlias is the name under which the guest reaches network.hostPorts.
	HostAlias = "host.kastl.internal"
	// HostAliasAddress is the guest loopback address of HostAlias, where the agent listens
	// on the host ports (not 127.0.0.1, which belongs to the services of the guest).
	HostAliasAddress = "127.0.2.1"
	// EgressCAPath is where the agent installs the certificate of the egress proxy's CA.
	EgressCAPath = "/usr/local/share/ca-certificates/kastl-egress.crt"

	// GuestAddress is the static guest IPv4 address in CIDR notation.
	GuestAddress = "10.0.2.15/24"
	// GuestGateway is the IPv4 gateway announced by passt.
	GuestGateway = "10.0.2.2"
	// GuestDNS is the DNS address forwarded by passt to the host resolver.
	GuestDNS = "10.0.2.3"

	// blockSize is the alignment of the seed disk image.
	blockSize = 4096
	// maxSize bounds the seed size the agent is willing to read.
	maxSize = 1 << 20
)

// Seed is the guest configuration written by the host.
type Seed struct {
	Version  int    `json:"version"`
	Hostname string `json:"hostname"`
	// User is the login user (name or numeric UID) inside the guest.
	User string `json:"user"`
	// Env holds KEY=VALUE pairs applied to SSH sessions and login shells.
	Env []string `json:"env"`
	// HostKey is the PEM encoded SSH host private key.
	HostKey string `json:"hostKey"`
	// AuthorizedKeys holds authorized_keys lines for User.
	AuthorizedKeys []string `json:"authorizedKeys"`
	// Network enables the virtio-net interface configuration.
	Network bool `json:"network"`
	// ForwardPorts are the additional guest TCP ports reachable from the host via vsock.
	// SSH (22) is never listed (the config rejects it); the agent always forwards it.
	ForwardPorts []int `json:"forwardPorts"`
	// Mounts are virtiofs shares to mount after /home is set up.
	Mounts []Mount `json:"mounts"`
	// RepoHomePath is the repository copy relative to the login user's home, e.g. src/kastl.
	// The agent reports its status (branch heads, uncommitted files) to the host.
	RepoHomePath string `json:"repoHomePath,omitempty"`
	// MachineID is the stable /etc/machine-id of the VM (32 lowercase hex characters).
	MachineID string `json:"machineId"`
	// Timezone is the IANA time zone name of the host (e.g. "Europe/Vienna"); empty keeps
	// the image setting.
	Timezone string `json:"timezone"`
	// TimezoneData is the TZif content of Timezone from the host. The agent installs it as
	// /etc/localtime if the image lacks the zone (e.g. no tzdata package). May be empty.
	TimezoneData []byte `json:"timezoneData,omitempty"`
	// Egress sends the internet of the guest through kastl's egress proxy on the host
	// (network.internet with a host list, or credentials) instead of a network device:
	// the agent redirects outgoing TCP and DNS over vsock (EgressConnectPort,
	// EgressDNSPort). Network is false then.
	Egress bool `json:"egress,omitempty"`
	// HostPorts are ports on the host's loopback the guest reaches at HostAlias.
	HostPorts []int `json:"hostPorts,omitempty"`
	// EgressCA is the PEM certificate of the egress proxy's CA (with credentials): the agent
	// adds it to the trust store of the guest. Empty removes it.
	EgressCA string `json:"egressCa,omitempty"`
	// Claude holds the Claude Code login kept on the host (credentials with service
	// claude); the agent writes it with placeholder tokens for the login user.
	Claude *ClaudeLogin `json:"claude,omitempty"`
	// Codex is the host's ChatGPT login for Codex (credentials with service codex), nil
	// without one.
	Codex *CodexLogin `json:"codex,omitempty"`
	// Registries are container registry logins (credentials with registry): the agent
	// writes them for the login user into ~/.config/containers/auth.json (podman, buildah,
	// skopeo) and ~/.docker/config.json, with placeholders as passwords.
	Registries []RegistryLogin `json:"registries,omitempty"`
}

// ClaudeLogin describes the Claude subscription login of the host (see package egress):
// the agent writes ~/.claude/.credentials.json with placeholder tokens, so Claude Code is
// logged in without holding the real tokens.
type ClaudeLogin struct {
	// AccessToken and RefreshToken are the placeholders the egress proxy replaces.
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	// ExpiresAt is the expiry of the real access token (Unix milliseconds).
	ExpiresAt int64 `json:"expiresAt"`
	// Scopes are the OAuth scopes of the login.
	Scopes []string `json:"scopes"`
	// SubscriptionType is the plan of the account as Claude Code names it (pro, max, team,
	// enterprise), empty if it has none or the host does not know it (PlanKnown).
	SubscriptionType string `json:"subscriptionType,omitempty"`
	// PlanKnown tells that the host learned the plan: an empty SubscriptionType then means an
	// account without one, and a plan in the VM's file is outdated.
	PlanKnown bool `json:"planKnown,omitempty"`
}

// CodexLogin describes the ChatGPT login of the host for Codex (see package egress): the
// agent writes ~/.codex/auth.json with these placeholders.
type CodexLogin struct {
	// IDToken is an unsigned JWT that names the account and its plan, which Codex reads.
	IDToken string `json:"idToken"`
	// AccessToken and RefreshToken are the placeholders the egress proxy replaces.
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	// AccountID is the ChatGPT workspace; Codex sends it with every request.
	AccountID string `json:"accountId,omitempty"`
}

// MaxTZifSize bounds a zoneinfo file passed in the seed; real ones are a few KiB.
const MaxTZifSize = 64 << 10

// IsTZif reports whether data looks like a zoneinfo file of acceptable size.
func IsTZif(data []byte) bool {
	return len(data) <= MaxTZifSize && bytes.HasPrefix(data, []byte("TZif"))
}

// Mount is a virtiofs share provided by the host.
type Mount struct {
	// Tag is the virtiofs tag announced by cloud-hypervisor.
	Tag string `json:"tag"`
	// Target is the absolute mount point. Empty if HomeTarget is set.
	Target string `json:"target"`
	// HomeTarget is the mount point relative to the login user's home. A separate field
	// instead of a relative Target, so a relative path is never resolved against the
	// agent's working directory.
	HomeTarget string `json:"homeTarget,omitempty"`
	ReadOnly   bool   `json:"readOnly"`
}

// Path returns the mount point for display: Target, or HomeTarget prefixed with "~/".
func (m Mount) Path() string {
	if m.HomeTarget != "" {
		return "~/" + m.HomeTarget
	}
	return m.Target
}

// MountTag returns the virtiofs tag of the i-th mount.
func MountTag(i int) string {
	return fmt.Sprintf("kastl-mount%d", i)
}

// VsockPort returns the vsock port used to forward the given guest TCP port.
func VsockPort(tcpPort int) uint32 {
	return uint32(ForwardPortBase + tcpPort)
}

// Encode serializes the seed as JSON padded with NUL bytes to a multiple of the block size.
func Encode(s *Seed) ([]byte, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("encode seed: %w", err)
	}
	if len(data) >= maxSize {
		return nil, fmt.Errorf("seed too large: %d bytes", len(data))
	}

	size := (len(data)/blockSize + 1) * blockSize
	out := make([]byte, size)
	copy(out, data)
	return out, nil
}

// Decode reads a seed from r, which may be NUL padded.
func Decode(r io.Reader) (*Seed, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxSize))
	if err != nil {
		return nil, fmt.Errorf("read seed: %w", err)
	}

	end := bytes.IndexByte(data, 0)
	if end >= 0 {
		data = data[:end]
	}
	if len(data) == 0 {
		return nil, errors.New("seed is empty")
	}

	var s Seed
	err = json.Unmarshal(data, &s)
	if err != nil {
		return nil, fmt.Errorf("decode seed: %w", err)
	}
	if s.Version != Version {
		return nil, fmt.Errorf("unsupported seed version %d, expected %d", s.Version, Version)
	}
	return &s, nil
}

// RegistryLogin is a container registry login of the login user.
type RegistryLogin struct {
	// Host is the registry host name.
	Host string `json:"host"`
	// Username and Password are what the tools send (Password: the credential's placeholder).
	Username string `json:"username"`
	Password string `json:"password"`
}
