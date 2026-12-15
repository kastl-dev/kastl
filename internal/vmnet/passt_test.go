package vmnet

import (
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPasstArgs(t *testing.T) {
	joined := strings.Join(PasstArgs("/p.sock"), " ")
	for _, want := range []string{
		"--vhost-user", "--foreground", "--socket /p.sock",
		"--address 10.0.2.15", "--netmask 24", "--gateway 10.0.2.2",
		"--dns-forward 10.0.2.3", "--dns-host " + namespaceDNS,
		"--no-map-gw", "--tcp-ports none", "--udp-ports none",
	} {
		assert.Contains(t, joined, want)
	}
}

func TestPastaCommand(t *testing.T) {
	argv := PastaCommand(1234, "/run/pasta.pid")
	require.Equal(t, "pasta", argv[0])
	// pasta joins the namespaces of the sandbox (the last argument) and runs no command.
	assert.Equal(t, "1234", argv[len(argv)-1])
	assert.NotContains(t, argv, "--")
	joined := strings.Join(argv[1:len(argv)-1], " ")
	for _, want := range []string{
		"--config-net", "--foreground", "--pid /run/pasta.pid", "--no-netns-quit",
		"--address " + namespaceAddress, "--gateway " + namespaceGateway,
		"--dns-forward " + namespaceDNS, "--no-map-gw",
		// Nothing is forwarded between the namespace and the host.
		"--tcp-ports none", "--udp-ports none", "--tcp-ns none", "--udp-ns none",
	} {
		assert.Contains(t, joined, want)
	}
}

func TestSandboxCommand(t *testing.T) {
	allow := []netip.Prefix{netip.MustParsePrefix("100.64.12.34/32")}
	block := []netip.Prefix{netip.MustParsePrefix("2001:db8:1::/64")}
	argv, err := SandboxCommand("/usr/bin/kastl", PasstCommand("/p.sock"), "/c.sock", allow, block)
	require.NoError(t, err)

	require.Len(t, argv, 3)
	assert.Equal(t, []string{"/usr/bin/kastl", SandboxArg}, argv[:2])
	var spec SandboxSpec
	require.NoError(t, json.Unmarshal([]byte(argv[2]), &spec))
	assert.Equal(t, allow, spec.Allow)
	assert.Equal(t, block, spec.Block)
	assert.Equal(t, "/c.sock", spec.ControlSocket)
	assert.Equal(t, netip.MustParseAddr(namespaceDNS), spec.DNS)
	assert.Equal(t, netip.MustParseAddr(namespaceGateway), spec.Gateway)
	assert.Equal(t, append([]string{"passt"}, PasstArgs("/p.sock")...), spec.Argv)
}

func TestBlockedPrefixes(t *testing.T) {
	blocked := BlockedPrefixes()
	contains := func(addr string) bool {
		return slices.ContainsFunc(blocked, func(p netip.Prefix) bool { return p.Contains(netip.MustParseAddr(addr)) })
	}
	for _, prefix := range blocked {
		assert.Equal(t, prefix.Masked(), prefix, "%s is not masked", prefix)
	}
	for _, addr := range []string{
		"100.64.0.1", "100.127.255.254", "10.1.2.3", "172.20.0.1", "192.168.178.1", "127.0.0.1",
		"169.254.169.254", "0.0.0.0", "224.0.0.251", "255.255.255.255",
		"::1", "::", "fd7a:115c:a1e0::1", "fe80::1", "ff02::1", "::ffff:192.168.0.1",
		"64:ff9b::a01:203", "64:ff9b::6440:1", "64:ff9b::c0a8:101", // NAT64 of 10.1.2.3, 100.64.0.1, 192.168.1.1.
		namespaceAddress, namespaceGateway, namespaceDNS,
	} {
		assert.True(t, contains(addr), "%s must be blocked", addr)
	}
	for _, addr := range []string{"1.1.1.1", "8.8.8.8", "100.128.0.1", "172.32.0.1", "2606:4700::1111", "64:ff9b::808:808"} {
		assert.False(t, contains(addr), "%s must stay reachable", addr)
	}
}

func TestNAT64(t *testing.T) {
	assert.Equal(t, netip.MustParsePrefix("64:ff9b::a00:0/104"), nat64(netip.MustParsePrefix("10.0.0.0/8")))
	assert.Equal(t, netip.MustParsePrefix("64:ff9b::6440:0/106"), nat64(netip.MustParsePrefix("100.64.0.0/10")))
}
