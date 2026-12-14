package netfilter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/nftables/expr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/vmnet"
)

func TestRules(t *testing.T) {
	filter := Filter{
		Allow: []netip.Prefix{netip.MustParsePrefix("100.64.12.34/32"), netip.MustParsePrefix("192.168.1.7/24")},
		DNS:   netip.MustParseAddr("169.254.1.1"),
	}
	rules := filter.rules()
	blocked := vmnet.BlockedPrefixes()
	require.Len(t, rules, 3+len(blocked))
	// Exceptions come first: the first matching rule decides.
	assert.Equal(t, filterRule{Prefix: netip.MustParsePrefix("169.254.1.1/32"), Accept: true}, rules[0])
	assert.Equal(t, filterRule{Prefix: netip.MustParsePrefix("100.64.12.34/32"), Accept: true}, rules[1])
	assert.Equal(t, filterRule{Prefix: netip.MustParsePrefix("192.168.1.0/24"), Accept: true}, rules[2], "masked")
	for i, prefix := range blocked {
		assert.Equal(t, filterRule{Prefix: prefix}, rules[3+i])
	}
}

func TestRuleExprs(t *testing.T) {
	tests := []struct {
		name string
		rule filterRule
		want []expr.Any
	}{
		{
			name: "IPv4 prefix",
			rule: filterRule{Prefix: netip.MustParsePrefix("100.64.0.0/10")},
			want: []expr.Any{
				&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
				&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: []byte{0xff, 0xc0, 0, 0}, Xor: []byte{0, 0, 0, 0}},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{100, 64, 0, 0}},
				&expr.Verdict{Kind: expr.VerdictDrop},
			},
		},
		{
			name: "IPv6 address",
			rule: filterRule{Prefix: netip.MustParsePrefix("::1/128"), Accept: true},
			want: []expr.Any{
				&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV6}},
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 24, Len: 16},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: netip.MustParseAddr("::1").AsSlice()},
				&expr.Verdict{Kind: expr.VerdictAccept},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ruleExprs(tt.rule))
		})
	}
}

func TestPrefixMask(t *testing.T) {
	assert.Equal(t, []byte{0xff, 0xf0, 0, 0}, prefixMask(netip.MustParsePrefix("172.16.0.0/12")))
	assert.Equal(t, []byte{0xfe, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, prefixMask(netip.MustParsePrefix("fc00::/7")))
	assert.Equal(t, []byte{0, 0, 0, 0}, prefixMask(netip.MustParsePrefix("0.0.0.0/0")))
}

func TestRunErrors(t *testing.T) {
	_, err := Run("{")
	require.ErrorContains(t, err, "decode passt sandbox spec")
	_, err = Run(`{"argv":[]}`)
	require.ErrorContains(t, err, "no command")
}

// childEnv makes the test binary run filterChild inside the namespace of TestApply.
const childEnv = "KASTL_NETFILTER_TEST_CHILD"

// noNFTablesExit is the exit code of the child if the kernel lacks nf_tables.
const noNFTablesExit = 3

func TestMain(m *testing.M) {
	var err error
	switch {
	case os.Getenv(childEnv) != "":
		err = filterChild(os.Getenv(childEnv))
	case os.Getenv(updateChildEnv) != "":
		err = updateChild()
	default:
		os.Exit(m.Run())
	}
	switch {
	case errors.Is(err, unix.EPROTONOSUPPORT) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EAFNOSUPPORT):
		_, _ = fmt.Fprintln(os.Stderr, err) // The parent shows it; nothing to do if it fails.
		os.Exit(noNFTablesExit)
	case err != nil:
		_, _ = fmt.Fprintln(os.Stderr, err) // The parent shows it; nothing to do if it fails.
		os.Exit(1)
	}
	os.Exit(0)
}

// filterChild runs as root of a fresh user and network namespace (TestApply). It adds the
// local addresses 10.9.0.1-3, installs a filter with the exceptions allow (JSON) and the
// DNS address 10.9.0.3, and prints how connections to several destinations end.
func filterChild(allow string) error {
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return err
	}
	// The loopback device of a new network namespace is down.
	err = netlink.LinkSetUp(lo)
	if err != nil {
		return err
	}
	for _, addr := range []string{"10.9.0.1/32", "10.9.0.2/32", "10.9.0.3/32"} {
		parsed, err := netlink.ParseAddr(addr)
		if err != nil {
			return err
		}
		err = netlink.AddrAdd(lo, parsed)
		if err != nil {
			return err
		}
	}
	ln, err := net.Listen("tcp", "0.0.0.0:7777")
	if err != nil {
		return err
	}
	defer ln.Close()

	var prefixes []netip.Prefix
	err = json.Unmarshal([]byte(allow), &prefixes)
	if err != nil {
		return err
	}
	filter := Filter{Allow: prefixes, DNS: netip.MustParseAddr("10.9.0.3")}
	err = filter.Apply()
	if err != nil {
		return err
	}
	routeErrs := filter.AddRoutes()
	if len(routeErrs) > 0 {
		return errors.Join(routeErrs...)
	}

	results := map[string]string{}
	for _, addr := range []string{"10.9.0.1", "10.9.0.2", "10.9.0.3", "100.64.1.1", "192.168.1.1", "127.0.0.1"} {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(addr, "7777"), 500*time.Millisecond)
		var netErr net.Error
		switch {
		case err == nil:
			results[addr] = "open"
			_ = conn.Close() // Only the connect matters.
		case errors.Is(err, unix.EACCES):
			results[addr] = "rejected"
		case errors.As(err, &netErr) && netErr.Timeout():
			results[addr] = "dropped"
		default:
			results[addr] = err.Error()
		}
	}
	return json.NewEncoder(os.Stdout).Encode(results)
}

// TestApply installs the filter in a new user and network namespace (unshare -rn, like
// pasta) and checks real connections.
func TestApply(t *testing.T) {
	out := runInNamespace(t, childEnv+`=["10.9.0.2/32"]`)

	var results map[string]string
	require.NoError(t, json.Unmarshal(out, &results), "output: %s", out)
	assert.Equal(t, map[string]string{
		"10.9.0.1":    "dropped",  // 10/8 has an exception, so only nftables blocks it.
		"10.9.0.2":    "open",     // Exception.
		"10.9.0.3":    "open",     // DNS.
		"100.64.1.1":  "rejected", // Prohibit route: fails at once.
		"192.168.1.1": "rejected",
		"127.0.0.1":   "dropped", // Local routes come before the prohibit route.
	}, results)
}

func TestRoutePlan(t *testing.T) {
	prefixes := func(values ...string) []netip.Prefix {
		out := make([]netip.Prefix, 0, len(values))
		for _, value := range values {
			out = append(out, netip.MustParsePrefix(value))
		}
		return out
	}
	without := func(remove ...string) []netip.Prefix {
		var out []netip.Prefix
		for _, prefix := range vmnet.BlockedPrefixes() {
			if !prefix.Addr().Is4In6() && !slices.Contains(prefixes(remove...), prefix) {
				out = append(out, prefix)
			}
		}
		return out
	}

	tests := []struct {
		name         string
		filter       Filter
		wantProhibit []netip.Prefix
		wantVia      []netip.Prefix
	}{
		{
			name: "exceptions routed via the gateway",
			filter: Filter{
				Allow:   prefixes("100.64.12.34/32", "192.168.1.0/24", "100.64.12.34/32"),
				DNS:     netip.MustParseAddr("169.254.1.1"),
				Gateway: netip.MustParseAddr("169.254.2.1"),
			},
			wantProhibit: without(),
			wantVia:      prefixes("100.64.12.34/32", "169.254.1.1/32", "192.168.1.0/24"),
		},
		{
			name: "without gateway the ranges of exceptions get no prohibit route",
			filter: Filter{
				Allow: prefixes("100.64.12.34/32"),
				DNS:   netip.MustParseAddr("169.254.1.1"),
			},
			wantProhibit: without("100.64.0.0/10", "169.254.0.0/16"),
		},
		{
			name: "IPv6 exception without IPv6 gateway",
			filter: Filter{
				Allow:   prefixes("fd00::/16"),
				DNS:     netip.MustParseAddr("169.254.1.1"),
				Gateway: netip.MustParseAddr("169.254.2.1"),
			},
			wantProhibit: without("fc00::/7"),
			wantVia:      prefixes("169.254.1.1/32"),
		},
		{
			name: "blocked range within an exception",
			filter: Filter{
				Allow:   prefixes("10.0.0.0/8", "fe80::/10"),
				DNS:     netip.MustParseAddr("169.254.1.1"),
				Gateway: netip.MustParseAddr("169.254.2.1"),
			},
			wantProhibit: without("10.0.0.0/8", "fe80::/10"),
			wantVia:      prefixes("169.254.1.1/32"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prohibit, via := tt.filter.routePlan()
			assert.Equal(t, tt.wantProhibit, prohibit)
			assert.ElementsMatch(t, tt.wantVia, via)
		})
	}
}

func TestBlockFromHostRoutes(t *testing.T) {
	lan := netip.MustParsePrefix("2a02:8070:1:2::/64")
	vpn := netip.MustParsePrefix("93.184.0.0/16")
	vpnNAT64 := netip.MustParsePrefix("64:ff9b::5db8:0/112")
	filter := Filter{
		Allow:   []netip.Prefix{netip.MustParsePrefix("93.184.216.34/32")},
		Block:   []netip.Prefix{lan, vpn},
		DNS:     netip.MustParseAddr("169.254.1.1"),
		Gateway: netip.MustParseAddr("169.254.2.1"),
	}
	rules := filter.rules()
	assert.Equal(t, []filterRule{{Prefix: lan}, {Prefix: vpn}, {Prefix: vpnNAT64}}, rules[len(rules)-3:],
		"dropped after the exceptions, IPv4 ones also as NAT64")

	prohibit, via := filter.routePlan()
	assert.Contains(t, prohibit, lan)
	assert.Contains(t, prohibit, vpn)
	assert.Contains(t, prohibit, vpnNAT64)
	assert.Contains(t, via, netip.MustParsePrefix("93.184.216.34/32"), "the exception within a host route")
}

func TestNAT64(t *testing.T) {
	tests := []struct {
		prefix string
		want   string
	}{
		{prefix: "93.184.0.0/16", want: "64:ff9b::5db8:0/112"},
		{prefix: "192.168.178.0/24", want: "64:ff9b::c0a8:b200/120"},
		{prefix: "203.0.113.7/32", want: "64:ff9b::cb00:7107/128"},
		{prefix: "10.1.2.3/8", want: "64:ff9b::a00:0/104"}, // Masked.
	}
	for _, tt := range tests {
		t.Run(tt.prefix, func(t *testing.T) {
			got := nat64(netip.MustParsePrefix(tt.prefix))
			assert.Equal(t, netip.MustParsePrefix(tt.want), got)
			assert.True(t, got.Contains(netip.MustParseAddr("64:ff9b::"+tt.prefix[:strings.Index(tt.prefix, "/")])), "contains the translated address")
		})
	}
}

// updateChildEnv makes the test binary run updateChild inside the namespace of TestUpdate.
const updateChildEnv = "KASTL_NETFILTER_TEST_UPDATE_CHILD"

// updateChild runs as root of a fresh user and network namespace (TestUpdate): it installs a
// filter, serves the control socket like the sandbox and changes the blocked host routes
// through it with SendUpdate, recording how connections end after each step.
func updateChild() error {
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return err
	}
	err = netlink.LinkSetUp(lo)
	if err != nil {
		return err
	}
	for _, addr := range []string{"10.9.0.1/32", "203.0.113.5/32"} {
		parsed, err := netlink.ParseAddr(addr)
		if err != nil {
			return err
		}
		err = netlink.AddrAdd(lo, parsed)
		if err != nil {
			return err
		}
	}
	ln, err := net.Listen("tcp", "0.0.0.0:7777")
	if err != nil {
		return err
	}
	defer ln.Close()

	control := &controller{filter: Filter{DNS: netip.MustParseAddr("10.9.0.1")}}
	err = control.filter.Apply()
	if err != nil {
		return err
	}
	routeErrs := control.filter.AddRoutes()
	if len(routeErrs) > 0 {
		return errors.Join(routeErrs...)
	}
	dir, err := os.MkdirTemp("", "netfilter")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "control.sock")
	controlLn, err := listenControl(socket)
	if err != nil {
		return err
	}
	defer controlLn.Close()
	go control.serve(controlLn)
	info, err := os.Stat(socket)
	if err != nil {
		return err
	}

	results := map[string]string{"socket mode": info.Mode().Perm().String()}
	record := func(step string, addrs ...string) {
		for _, addr := range addrs {
			results[step+" "+addr] = dialResult(addr)
		}
		routes, _ := netlink.RouteList(nil, netlink.FAMILY_V4) // Missing routes show as none.
		var prohibited []string
		for _, route := range routes {
			if route.Type == unix.RTN_PROHIBIT {
				prohibited = append(prohibited, route.Dst.String())
			}
		}
		results[step+" prohibit count"] = strconv.Itoa(len(prohibited))
		results[step+" prohibit 203.0.113.0/24"] = strconv.FormatBool(slices.Contains(prohibited, "203.0.113.0/24"))
	}
	record("start", "203.0.113.5")

	err = SendUpdate(context.Background(), socket, []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")})
	if err != nil {
		return err
	}
	record("blocked", "203.0.113.5", "203.0.113.99")

	err = SendUpdate(context.Background(), socket, nil)
	if err != nil {
		return err
	}
	record("unblocked", "203.0.113.5")
	return json.NewEncoder(os.Stdout).Encode(results)
}

// dialResult describes how a TCP connection to port 7777 of addr ends.
func dialResult(addr string) string {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(addr, "7777"), 500*time.Millisecond)
	var netErr net.Error
	switch {
	case err == nil:
		_ = conn.Close() // Only the connect matters.
		return "open"
	case errors.Is(err, unix.EACCES):
		return "rejected"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "dropped"
	default:
		return err.Error()
	}
}

// TestUpdate replaces the blocked host routes of a running sandbox through its control
// socket (what the daemon does when the host routes change) in a new user and network
// namespace, and checks real connections and routes after each step.
func TestUpdate(t *testing.T) {
	out := runInNamespace(t, updateChildEnv+"=1")
	var results map[string]string
	require.NoError(t, json.Unmarshal(out, &results), "output: %s", out)
	base, err := strconv.Atoi(results["start prohibit count"])
	require.NoError(t, err)
	assert.Positive(t, base, "the fixed ranges have prohibit routes")
	assert.Equal(t, map[string]string{
		"socket mode":                       "-rw-------",
		"start 203.0.113.5":                 "open",
		"start prohibit count":              strconv.Itoa(base),
		"start prohibit 203.0.113.0/24":     "false",
		"blocked 203.0.113.5":               "dropped",  // Local address: only nftables applies.
		"blocked 203.0.113.99":              "rejected", // The prohibit route of the new block.
		"blocked prohibit count":            strconv.Itoa(base + 1),
		"blocked prohibit 203.0.113.0/24":   "true",
		"unblocked 203.0.113.5":             "open",
		"unblocked prohibit count":          strconv.Itoa(base),
		"unblocked prohibit 203.0.113.0/24": "false",
	}, results)
}

// runInNamespace runs the test binary with env in a new user and network namespace and
// returns its output. It skips the test if namespaces or nf_tables are unavailable.
func runInNamespace(t *testing.T, env string) []byte {
	t.Helper()
	_, err := exec.LookPath("unshare")
	if err != nil {
		t.Skip("unshare not found")
	}
	probe := exec.Command("unshare", "--user", "--map-root-user", "--net", "true")
	if probe.Run() != nil {
		t.Skip("unprivileged user and network namespaces are not available")
	}
	self, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.Command("unshare", "--user", "--map-root-user", "--net", self, "-test.run=^$")
	cmd.Env = append(os.Environ(), env)
	out, err := cmd.Output()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == noNFTablesExit {
		t.Skipf("no nf_tables in the kernel: %s", exitErr.Stderr)
	}
	if errors.As(err, &exitErr) {
		t.Fatalf("child failed: %v: %s", err, exitErr.Stderr)
	}
	require.NoError(t, err)
	return out
}

func TestWaitReady(t *testing.T) {
	// The daemon writes the byte once pasta configured the namespace.
	ready, signal, err := os.Pipe()
	require.NoError(t, err)
	_, err = signal.Write([]byte{1})
	require.NoError(t, err)
	require.NoError(t, signal.Close())
	require.NoError(t, waitReady(ready))

	// The daemon closes the pipe without the byte: pasta failed.
	ready, signal, err = os.Pipe()
	require.NoError(t, err)
	require.NoError(t, signal.Close())
	require.ErrorContains(t, waitReady(ready), "pasta did not configure the network namespace")

	// Started without the pipe.
	require.ErrorContains(t, waitReady(nil), "no readiness pipe")
}
