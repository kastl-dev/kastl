// Package vmnet provides outbound guest networking through passt in vhost-user mode.
//
// passt opens ordinary sockets for the connections of the guest, so it reaches whatever the
// host can route to, including the LAN and VPNs (NetBird, Tailscale). It has no filter of
// its own. Therefore passt runs in a network namespace of its own, connected to the host
// network by pasta, in which an nftables filter drops BlockedPrefixes (package netfilter).
// This needs no privileges: the namespace belongs to a user namespace of the host user.
//
//	daemon ─▶ kastl SandboxArg (new user + network namespace) ─exec─▶ passt ─▶ VM
//	       └▶ pasta <PID of the sandbox> (host network) ── tap ──▶ namespace of the sandbox
//
// The daemon creates the namespaces itself and pasta only joins them, instead of pasta
// running the sandbox as its command: SELinux confines pasta (pasta_t on Fedora), which may
// neither execute kastl from a home directory nor use nftables or start passt, but may join
// the namespaces of an unconfined process. The sandbox stays in the domain of the daemon,
// and passt transitions to its own domain as if the daemon started it directly.
package vmnet

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/kastl-dev/kastl/internal/seed"
)

// SandboxArg is the hidden first argument of kastl that runs netfilter.Run inside the
// namespaces the daemon created for it.
const SandboxArg = "__passt-sandbox"

// SandboxReadyFD is the file descriptor of the sandbox (the first extra file) from which it
// reads one byte once pasta configured the namespace (link, address, routes), before it
// adds its routes and starts passt. End of file instead means pasta failed.
const SandboxReadyFD = 3

// Addresses of the passt namespace. They are not visible to the guest; pasta translates
// them to host sockets. The namespace gets an address of its own instead of a copy of the
// host address, so a connection to the LAN address of the host (if allowed) leaves the
// namespace instead of ending at the namespace itself.
const (
	// namespaceAddress and namespaceGateway are the IPv4 address and gateway of the namespace.
	namespaceAddress = "169.254.2.2"
	namespaceGateway = "169.254.2.1"
	namespaceNetmask = "30"
	// namespaceDNS is forwarded by pasta to the first resolver of the host (also one on the
	// host loopback, which the namespace cannot reach), and used by passt for the guest.
	namespaceDNS = "169.254.1.1"
)

// SandboxSpec is passed by the daemon to netfilter.Run as JSON.
type SandboxSpec struct {
	// Allow are the destinations allowed in addition to the internet, exceptions from
	// BlockedPrefixes.
	Allow []netip.Prefix `json:"allow"`
	// Block are destinations blocked in addition to BlockedPrefixes (the routes of the
	// host that do not lead to the internet, netfilter.HostRoutePrefixes).
	Block []netip.Prefix `json:"block"`
	// DNS is the address pasta forwards to the host resolver; it is always allowed.
	DNS netip.Addr `json:"dns"`
	// Gateway is the IPv4 gateway of the namespace (see netfilter.Filter.Gateway).
	Gateway netip.Addr `json:"gateway"`
	// Argv is run after the filter is installed, normally passt.
	Argv []string `json:"argv"`
	// ControlSocket is the Unix socket on which the sandbox accepts new Block lists from the
	// daemon (netfilter.SendUpdate). Empty for none.
	ControlSocket string `json:"controlSocket,omitempty"`
}

// PasstArgs returns the passt arguments for an outbound-only vhost-user backend on socketPath.
// No ports are forwarded into the guest (SSH and forwards use vsock) and the gateway
// is not mapped to the host loopback. passt runs in the namespace of SandboxCommand, so DNS
// goes to the forwarder of pasta.
func PasstArgs(socketPath string) []string {
	addr, prefix, _ := strings.Cut(seed.GuestAddress, "/") // Constant is always in CIDR form.
	return []string{
		"--vhost-user",
		"--foreground",
		"--quiet",
		"--socket", socketPath,
		"--address", addr,
		"--netmask", prefix,
		"--gateway", seed.GuestGateway,
		"--dns-forward", seed.GuestDNS,
		"--dns-host", namespaceDNS,
		"--no-map-gw",
		"--tcp-ports", "none",
		"--udp-ports", "none",
	}
}

// PastaCommand returns the argv of pasta that connects the network namespace of the process
// pid (the sandbox, which also owns the user namespace pasta joins) to the host network and
// writes the PID of pasta to pidFile once the namespace is configured. Nothing is forwarded
// between the namespace and the host besides outbound connections (no ports in either
// direction, no host loopback through the gateway). pasta runs until it is stopped
// (--no-netns-quit): its watch for the end of the namespace opens the directory
// /proc/<pid>/ns, which SELinux denies pasta (pasta_t may only search directories of
// unconfined processes and open their namespace files).
func PastaCommand(pid int, pidFile string) []string {
	return []string{
		"pasta",
		"--config-net",
		"--foreground",
		"--quiet",
		"--pid", pidFile,
		"--no-netns-quit",
		"--address", namespaceAddress,
		"--netmask", namespaceNetmask,
		"--gateway", namespaceGateway,
		"--dns-forward", namespaceDNS,
		"--no-map-gw",
		"--tcp-ports", "none",
		"--udp-ports", "none",
		"--tcp-ns", "none",
		"--udp-ns", "none",
		strconv.Itoa(pid),
	}
}

// PasstCommand returns the argv of passt for the vhost-user socket socketPath.
func PasstCommand(socketPath string) []string {
	return append([]string{"passt"}, PasstArgs(socketPath)...)
}

// NamespaceDNSServer is the address of the DNS forwarder in the sandbox's namespace (to
// the host resolver), for programs that run there instead of passt (the egress proxy).
func NamespaceDNSServer() string {
	return namespaceDNS + ":53"
}

// SandboxCommand returns the argv of the sandbox that runs argv (passt, PasstCommand, or
// the egress proxy): self (the kastl executable) with SandboxArg, to be started in new user
// and network namespaces. It accepts updates of block on controlSocket (empty: none).
// allow are exceptions from BlockedPrefixes and block, block is blocked in addition.
func SandboxCommand(self string, argv []string, controlSocket string, allow, block []netip.Prefix) ([]string, error) {
	spec, err := json.Marshal(SandboxSpec{
		Allow:         allow,
		Block:         block,
		ControlSocket: controlSocket,
		DNS:           netip.MustParseAddr(namespaceDNS),
		Gateway:       netip.MustParseAddr(namespaceGateway),
		Argv:          argv,
	})
	if err != nil {
		return nil, fmt.Errorf("encode passt sandbox spec: %w", err)
	}
	return []string{self, SandboxArg, string(spec)}, nil
}
