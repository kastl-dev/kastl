// Package egress is kastl's egress proxy: in proxy mode the VM has no network device, and
// its agent sends every outgoing TCP connection and DNS query over vsock to this proxy on
// the host. The proxy allows only the hosts of network.internet (by the TLS server name or
// the HTTP Host header, never by the IP address the guest chose), resolves the names
// itself, and injects credentials: for the hosts of a credential it terminates TLS with a
// CA of the VM (name constraints limit it to those hosts) and replaces the placeholders the
// VM holds with the secrets of the host.
//
//	guest app ─TCP─▶ nftables redirect ─▶ agent ─vsock─▶ proxy ─▶ internet
//	                                                       │
//	daemon (secrets from files/commands) ─control socket──┘
//
// The proxy runs in the network namespace of the passt sandbox (package netfilter) instead
// of passt, so its own connections pass the same filter of private networks. It runs as a
// separate process: it parses what the guest sends, which must not happen in the daemon.
package egress

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/kastl-dev/kastl/internal/config"
)

// Arg is the hidden first argument of kastl that runs the egress proxy (Run). The passt
// sandbox starts it in its network namespace.
const Arg = "__egress-proxy"

// Spec configures the proxy process; the daemon passes it as JSON.
type Spec struct {
	// ConnectSocket, DNSSocket are the Unix sockets the guest's vsock connections arrive on
	// (<vsock socket>_<seed.EgressConnectPort> and _<seed.EgressDNSPort>).
	ConnectSocket string `json:"connectSocket"`
	DNSSocket     string `json:"dnsSocket"`
	// ControlSocket is where the daemon connects to hand over secrets (see Control).
	ControlSocket string `json:"controlSocket"`
	// StatusFile receives the Status of the proxy (blocked hosts, credentials).
	StatusFile string `json:"statusFile"`
	// DNSServer is the resolver of the namespace (pasta forwards it to the host's).
	DNSServer string `json:"dnsServer"`
	// Hosts are the host lists of network.internet; a host must match each. None: all
	// hosts (open mode, used with credentials only).
	Hosts [][]string `json:"hosts,omitempty"`
	// Credentials are injected into requests to their hosts.
	Credentials []Credential `json:"credentials,omitempty"`
	// CACert, CAKey are the PEM files of the VM's CA (with credentials).
	CACert string `json:"caCert,omitempty"`
	CAKey  string `json:"caKey,omitempty"`
	// TokenDir holds the logins of login credentials (Claude, Codex), shared by all VMs.
	TokenDir string `json:"tokenDir,omitempty"`
	// TestHosts resolve names to fixed addresses (with a port: connections to any port of
	// the name go there) and TestRootCA is an additional root
	// certificate for upstream servers (PEM file). Only the end-to-end tests set them, from
	// the host environment (TestHostsEnv, TestRootCAEnv), never from a config.
	TestHosts  map[string][]netip.AddrPort `json:"testHosts,omitempty"`
	TestRootCA string                      `json:"testRootCa,omitempty"`
}

// Environment variables of the end-to-end tests (read by kastl start on the host).
const (
	// TestHostsEnv is "name=address,name=address:port" (see ParseTestHosts).
	TestHostsEnv = "KASTL_EGRESS_TEST_HOSTS"
	// TestRootCAEnv is the path of a PEM certificate upstream servers may be signed by.
	TestRootCAEnv = "KASTL_EGRESS_TEST_ROOT_CA"
)

// Credential is a credential as the proxy needs it: no secret (that comes over the
// control socket or, for logins, from the token store).
type Credential struct {
	Name    string   `json:"name"`
	Service string   `json:"service,omitempty"`
	Hosts   []string `json:"hosts"`
	// Headers are replaced in addition to Authorization and X-Api-Key.
	Headers []string `json:"headers,omitempty"`
	// Placeholder is what the VM sends instead of the secret.
	Placeholder string `json:"placeholder"`
	// Login marks a subscription (tokens from logins in the VM, see claude.go and codex.go).
	Login bool `json:"login,omitempty"`
	// Registry marks a container registry: tokens its token endpoint hands out for the
	// secret are kept out of the VM too (see registry.go).
	Registry bool `json:"registry,omitempty"`
}

// CredentialFromConfig converts a resolved config credential.
func CredentialFromConfig(c config.Credential) Credential {
	out := Credential{
		Name:        c.Name,
		Service:     c.Service,
		Hosts:       c.Hosts,
		Headers:     c.Headers,
		Placeholder: config.Placeholder(c.Name),
		Login:       c.Login(),
		Registry:    c.RegistryLogin(),
	}
	if out.Login {
		out.Placeholder = ClaudeAccessPlaceholder
		if c.Service == config.ServiceCodex {
			out.Placeholder = CodexAccessPlaceholder
		}
	}
	return out
}

// ParseTestHosts parses the value of TestHostsEnv: comma-separated name=address entries,
// the address with an optional port (port 0: the port the guest asked for).
func ParseTestHosts(value string) (map[string][]netip.AddrPort, error) {
	hosts := map[string][]netip.AddrPort{}
	for entry := range strings.SplitSeq(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, address, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("%s: entry %q is not name=address", TestHostsEnv, entry)
		}
		addrPort, err := netip.ParseAddrPort(address)
		if err != nil {
			addr, addrErr := netip.ParseAddr(address)
			if addrErr != nil {
				return nil, fmt.Errorf("%s: entry %q: %w", TestHostsEnv, entry, addrErr)
			}
			addrPort = netip.AddrPortFrom(addr, 0)
		}
		name = normalizeHost(name)
		hosts[name] = append(hosts[name], addrPort)
	}
	return hosts, nil
}
