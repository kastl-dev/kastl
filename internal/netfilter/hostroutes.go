package netfilter

import (
	"fmt"
	"net"
	"net/netip"
	"slices"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/vmnet"
)

// HostRoutePrefixes returns the destinations the host does not reach through a default
// route, read from all routing tables of the calling process's network namespace (the
// host): on-link networks (the LAN, also with global IPv6 addresses), routes of VPNs (also
// policy routing tables such as NetBird's, and VPN ranges with public addresses), container
// bridges and the host's own addresses. The guest gets only what the host sends to the
// internet. Prefixes within vmnet.BlockedPrefixes or another result are left out.
//
// The result is a snapshot: networks that appear later (another WLAN, a VPN connected
// after the start) are not covered until the VM restarts; vmnet.BlockedPrefixes still are.
func HostRoutePrefixes() ([]netip.Prefix, error) {
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_ALL,
		&netlink.Route{Table: unix.RT_TABLE_UNSPEC}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return nil, fmt.Errorf("list host routes: %w", err)
	}
	return nonDefaultPrefixes(routes), nil
}

// nextHop is where a route sends packets.
type nextHop struct {
	link    int
	gateway netip.Addr
}

// hops returns the next hops of route (several for a multipath route).
func hops(route netlink.Route) []nextHop {
	if len(route.MultiPath) == 0 {
		gateway, _ := netip.AddrFromSlice(route.Gw) // Invalid without gateway.
		return []nextHop{{link: route.LinkIndex, gateway: gateway.Unmap()}}
	}
	out := make([]nextHop, 0, len(route.MultiPath))
	for _, path := range route.MultiPath {
		gateway, _ := netip.AddrFromSlice(path.Gw)
		out = append(out, nextHop{link: path.LinkIndex, gateway: gateway.Unmap()})
	}
	return out
}

// routePrefix returns the destination of route; a default route has none.
func routePrefix(route netlink.Route) (netip.Prefix, bool) {
	if route.Dst == nil {
		return netip.Prefix{}, false
	}
	addr, ok := netip.AddrFromSlice(route.Dst.IP)
	if !ok {
		return netip.Prefix{}, false
	}
	addr = addr.Unmap()
	ones, bits := route.Dst.Mask.Size()
	if bits == 0 {
		return netip.Prefix{}, false // Non-canonical mask.
	}
	if bits == net.IPv6len*8 && addr.Is4() {
		ones -= 96
	}
	return netip.PrefixFrom(addr, ones).Masked(), true
}

// defaultLike reports whether prefix covers so much that it stands for the internet, like
// the 0.0.0.0/1 and 128.0.0.0/1 routes of a full-tunnel VPN.
func defaultLike(prefix netip.Prefix) bool {
	if prefix.Addr().Is4() {
		return prefix.Bits() < 8
	}
	return prefix.Bits() < 16
}

// nonDefaultPrefixes implements HostRoutePrefixes for the given routes. A unicast route is
// kept unless it is default-like or goes through the gateway of a default route (a more
// specific route the same way as the internet); local routes (the host's own addresses)
// are always kept. Other types (broadcast, multicast, unreachable …) are ignored.
func nonDefaultPrefixes(routes []netlink.Route) []netip.Prefix {
	internet := map[nextHop]bool{}
	for _, route := range routes {
		prefix, ok := routePrefix(route)
		if route.Type != unix.RTN_UNICAST || (ok && !defaultLike(prefix)) {
			continue
		}
		for _, hop := range hops(route) {
			if hop.gateway.IsValid() {
				internet[hop] = true
			}
		}
	}

	var prefixes []netip.Prefix
	for _, route := range routes {
		prefix, ok := routePrefix(route)
		if !ok || defaultLike(prefix) {
			continue
		}
		switch route.Type {
		case unix.RTN_LOCAL:
		case unix.RTN_UNICAST:
			viaInternet := true
			for _, hop := range hops(route) {
				viaInternet = viaInternet && internet[hop]
			}
			if viaInternet {
				continue
			}
		default:
			continue
		}
		prefixes = append(prefixes, prefix)
	}
	return reducePrefixes(prefixes, vmnet.BlockedPrefixes())
}

// reducePrefixes sorts prefixes and removes duplicates and those within covered or within
// another of the prefixes.
func reducePrefixes(prefixes, covered []netip.Prefix) []netip.Prefix {
	// Wider prefixes first, so a prefix only needs to be compared with the kept ones.
	slices.SortFunc(prefixes, func(a, b netip.Prefix) int {
		if a.Bits() != b.Bits() {
			return a.Bits() - b.Bits()
		}
		return a.Addr().Compare(b.Addr())
	})
	var out []netip.Prefix
	for _, prefix := range prefixes {
		within := func(wider netip.Prefix) bool {
			return wider.Bits() <= prefix.Bits() && wider.Contains(prefix.Addr())
		}
		if slices.ContainsFunc(covered, within) || slices.ContainsFunc(out, within) {
			continue
		}
		out = append(out, prefix)
	}
	slices.SortFunc(out, func(a, b netip.Prefix) int {
		byAddr := a.Addr().Compare(b.Addr())
		if byAddr != 0 {
			return byAddr
		}
		return a.Bits() - b.Bits()
	})
	return out
}
