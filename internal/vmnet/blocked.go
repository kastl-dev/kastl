package vmnet

import "net/netip"

// nat64Prefix is the well-known NAT64 prefix (RFC 6052): a NAT64 gateway translates
// 64:ff9b::a.b.c.d to the IPv4 address a.b.c.d.
const nat64Prefix = "64:ff9b::/96"

// BlockedPrefixes returns the destinations the guest must not reach through passt:
// private networks (LAN), shared address space (CGNAT, used by VPNs such as NetBird and
// Tailscale), loopback, link-local, multicast and other reserved ranges, also as NAT64
// addresses (not every gateway refuses to translate them). Everything else (the internet)
// stays reachable, apart from the routes of the host that do not lead to the internet
// (netfilter.HostRoutePrefixes).
func BlockedPrefixes() []netip.Prefix {
	ipv4 := []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),      // "This network".
		netip.MustParsePrefix("10.0.0.0/8"),     // Private.
		netip.MustParsePrefix("100.64.0.0/10"),  // Shared address space (CGNAT, NetBird, Tailscale).
		netip.MustParsePrefix("127.0.0.0/8"),    // Loopback.
		netip.MustParsePrefix("169.254.0.0/16"), // Link-local (also cloud metadata services).
		netip.MustParsePrefix("172.16.0.0/12"),  // Private.
		netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments.
		netip.MustParsePrefix("192.168.0.0/16"), // Private.
		netip.MustParsePrefix("198.18.0.0/15"),  // Benchmarking.
		netip.MustParsePrefix("224.0.0.0/4"),    // Multicast.
		netip.MustParsePrefix("240.0.0.0/4"),    // Reserved and broadcast.
	}
	prefixes := append(ipv4,
		netip.MustParsePrefix("::/127"),         // Unspecified and loopback.
		netip.MustParsePrefix("::ffff:0:0/96"),  // IPv4-mapped (sent as IPv4 anyway).
		netip.MustParsePrefix("64:ff9b:1::/48"), // Local-use IPv4/IPv6 translation.
		netip.MustParsePrefix("fc00::/7"),       // Unique local (also NetBird/Tailscale IPv6).
		netip.MustParsePrefix("fe80::/10"),      // Link-local.
		netip.MustParsePrefix("fec0::/10"),      // Deprecated site-local.
		netip.MustParsePrefix("ff00::/8"),       // Multicast.
	)
	for _, prefix := range ipv4 {
		prefixes = append(prefixes, nat64(prefix))
	}
	return prefixes
}

// nat64 returns the NAT64 form of the IPv4 prefix, e.g. 64:ff9b::a00:0/104 for 10.0.0.0/8.
func nat64(prefix netip.Prefix) netip.Prefix {
	nat := netip.MustParsePrefix(nat64Prefix)
	bytes := nat.Addr().As16()
	ipv4 := prefix.Addr().As4()
	copy(bytes[12:], ipv4[:])
	return netip.PrefixFrom(netip.AddrFrom16(bytes), nat.Bits()+prefix.Bits())
}
