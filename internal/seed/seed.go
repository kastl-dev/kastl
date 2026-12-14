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
