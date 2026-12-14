package netfilter

import (
	"net"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// route returns a route to dst (empty: default route) on link via gateway (may be empty).
func route(t *testing.T, routeType, link int, dst, gateway string) netlink.Route {
	t.Helper()
	r := netlink.Route{Type: routeType, LinkIndex: link, Table: unix.RT_TABLE_MAIN}
	if dst != "" {
		_, ipNet, err := net.ParseCIDR(dst)
		require.NoError(t, err)
		r.Dst = ipNet
	}
	if gateway != "" {
		r.Gw = net.ParseIP(gateway)
	}
	return r
}

func TestNonDefaultPrefixes(t *testing.T) {
	const eth, wt, docker, wg = 2, 3, 4, 5
	unicast, local := unix.RTN_UNICAST, unix.RTN_LOCAL
	netbird := route(t, unicast, wt, "100.80.0.0/16", "")
	netbird.Table = 7120 // Own table of a VPN with policy routing.
	multipath := route(t, unicast, 0, "198.51.100.0/24", "")
	multipath.MultiPath = []*netlink.NexthopInfo{{LinkIndex: eth, Gw: net.ParseIP("192.168.1.1")}, {LinkIndex: wt, Gw: net.ParseIP("100.80.0.1")}}

	routes := []netlink.Route{
		route(t, unicast, eth, "", "192.168.1.1"),
		route(t, unicast, eth, "", "fe80::1"),
		route(t, unicast, eth, "192.168.1.0/24", ""),            // LAN, within 192.168/16.
		route(t, unicast, eth, "2a02:8070:1:2::/64", ""),        // LAN with global IPv6.
		route(t, unicast, eth, "203.0.113.0/24", "192.168.1.1"), // Same way as the internet.
		route(t, unicast, eth, "2001:db8:5::/48", "fe80::1"),    // Same way as the internet (IPv6).
		netbird, // Within 100.64/10.
		route(t, unicast, wt, "93.184.0.0/16", ""),     // VPN route to public addresses.
		route(t, unicast, wt, "93.184.216.0/24", ""),   // Within the one above.
		route(t, unicast, wg, "0.0.0.0/1", "10.8.0.1"), // Full tunnel: like a default route.
		route(t, unicast, wg, "128.0.0.0/1", "10.8.0.1"),
		route(t, unicast, wg, "2000::/3", ""),
		route(t, unicast, docker, "172.17.0.0/16", ""),             // Within 172.16/12.
		route(t, local, eth, "198.51.101.7/32", ""),                // Public address of the host.
		route(t, local, eth, "2a02:8070:1:2::5/128", ""),           // Within the LAN prefix.
		route(t, unix.RTN_BROADCAST, eth, "198.51.100.255/32", ""), // Ignored type.
		route(t, unix.RTN_UNREACHABLE, eth, "203.0.114.0/24", ""),  // Ignored type.
		multipath, // Partly through the VPN.
	}
	assert.Equal(t, []netip.Prefix{
		netip.MustParsePrefix("93.184.0.0/16"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("198.51.101.7/32"),
		netip.MustParsePrefix("2a02:8070:1:2::/64"),
	}, nonDefaultPrefixes(routes))
}

func TestNonDefaultPrefixesWithoutGateway(t *testing.T) {
	// A default route without gateway (point-to-point link) makes no route "internet":
	// routes without gateway are on-link networks.
	routes := []netlink.Route{
		route(t, unix.RTN_UNICAST, 7, "", ""),
		route(t, unix.RTN_UNICAST, 7, "203.0.113.0/24", ""),
	}
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}, nonDefaultPrefixes(routes))
}

func TestReducePrefixes(t *testing.T) {
	got := reducePrefixes([]netip.Prefix{
		netip.MustParsePrefix("203.0.113.0/25"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("10.1.0.0/16"),
		netip.MustParsePrefix("2001:db8::/32"),
	}, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")})
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("2001:db8::/32")}, got)
}

func TestHostRoutePrefixes(t *testing.T) {
	// The real routing table can be read without privileges.
	_, err := HostRoutePrefixes()
	require.NoError(t, err)
}
