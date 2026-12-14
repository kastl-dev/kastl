// Package netfilter restricts the destinations of passt: it runs inside the network
// namespace the daemon created for it (see vmnet.SandboxCommand), installs an nftables
// filter there, runs passt and replaces the filter when the routes of the host change (Run,
// SendUpdate). It is separate from vmnet, which the guest agent uses through config, so that
// the agent does not link nftables.
package netfilter

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/vmnet"
)

// filterTable is the name of the nftables table in the passt network namespace.
const filterTable = "kastl"

// filterRule accepts or drops packets to Prefix.
type filterRule struct {
	Prefix netip.Prefix
	Accept bool
}

// Filter restricts the destinations of the passt network namespace.
type Filter struct {
	// Allow are exceptions from vmnet.BlockedPrefixes (local override, e.g. an internal server).
	Allow []netip.Prefix
	// Block are destinations blocked in addition to vmnet.BlockedPrefixes, the
	// HostRoutePrefixes of the host.
	Block []netip.Prefix
	// DNS is the address pasta forwards to the host resolver. It is always allowed.
	DNS netip.Addr
	// Gateway is the IPv4 gateway of the namespace, used for routes of exceptions inside
	// blocked ranges (AddRoutes). Optional.
	Gateway netip.Addr
}

// rules returns the rules in evaluation order: the first matching rule decides.
func (f Filter) rules() []filterRule {
	rules := []filterRule{{Prefix: netip.PrefixFrom(f.DNS, f.DNS.BitLen()), Accept: true}}
	for _, prefix := range f.Allow {
		rules = append(rules, filterRule{Prefix: prefix.Masked(), Accept: true})
	}
	for _, prefix := range f.blocked() {
		rules = append(rules, filterRule{Prefix: prefix, Accept: false})
	}
	return rules
}

// blocked returns vmnet.BlockedPrefixes and Block, the IPv4 prefixes of Block also in their
// NAT64 form (like vmnet.BlockedPrefixes does for its IPv4 ranges): a NAT64 gateway would
// otherwise translate 64:ff9b::a.b.c.d to a host route's IPv4 network a.b.c.d.
func (f Filter) blocked() []netip.Prefix {
	prefixes := append(vmnet.BlockedPrefixes(), f.Block...)
	for _, prefix := range f.Block {
		if prefix.Addr().Is4() {
			prefixes = append(prefixes, nat64(prefix))
		}
	}
	return prefixes
}

// nat64Prefix is the well-known NAT64 prefix (RFC 6052), see vmnet.BlockedPrefixes.
const nat64Prefix = "64:ff9b::/96"

// nat64 returns the NAT64 form of the IPv4 prefix, e.g. 64:ff9b::a00:0/104 for 10.0.0.0/8.
func nat64(prefix netip.Prefix) netip.Prefix {
	nat := netip.MustParsePrefix(nat64Prefix)
	bytes := nat.Addr().As16()
	ipv4 := prefix.Masked().Addr().As4()
	copy(bytes[12:], ipv4[:])
	return netip.PrefixFrom(netip.AddrFrom16(bytes), nat.Bits()+prefix.Bits())
}

// routePlan returns the routes of AddRoutes: a prohibit route for every blocked prefix and
// a route via Gateway for every exception (Allow and DNS) inside a prohibited prefix, which
// wins as the more specific route. An exception that cannot get such a route (no Gateway
// of its family; the namespace has no fixed IPv6 gateway) leaves the blocked prefix
// around it without prohibit route, as that would reject the exception too; the nftables
// chain alone blocks such a range (connections time out there instead of failing at once).
// A blocked prefix within an exception gets no route either.
func (f Filter) routePlan() (prohibit, via []netip.Prefix) {
	exceptions := append([]netip.Prefix{netip.PrefixFrom(f.DNS, f.DNS.BitLen())}, f.Allow...)
	routable := func(exception netip.Prefix) bool {
		return f.Gateway.IsValid() && exception.Addr().Is4() == f.Gateway.Is4()
	}
	for _, blocked := range f.blocked() {
		if blocked.Addr().Is4In6() {
			// IPv4-mapped destinations are routed as IPv4 by the kernel; netlink cannot
			// express this range as an IPv6 route either.
			continue
		}
		var inside []netip.Prefix
		skip := false
		for _, exception := range exceptions {
			if !exception.Overlaps(blocked) {
				continue
			}
			// Overlapping prefixes contain each other.
			if exception.Bits() <= blocked.Bits() || !routable(exception) {
				skip = true
				break
			}
			inside = append(inside, exception)
		}
		if skip {
			continue
		}
		prohibit = append(prohibit, blocked)
		for _, exception := range inside {
			if !slices.Contains(via, exception) {
				via = append(via, exception)
			}
		}
	}
	return prohibit, via
}

// AddRoutes adds the routes of routePlan to the main routing table of the calling
// process's network namespace: connect and sendto to a prohibited range fail at once with
// EACCES, and passt answers the guest with a reset or ICMP error instead of letting it wait
// for a timeout. The routes only speed up the rejection; Apply enforces the filter. It
// returns the routes that could not be added (e.g. IPv6 disabled on the host), for logging.
func (f Filter) AddRoutes() []error {
	return f.SyncRoutes(Filter{})
}

// SyncRoutes changes the routes of old's routePlan (installed before; the zero Filter for
// none) to those of f: it adds the missing ones first (exceptions before prohibit routes,
// which would reject them meanwhile) and then removes those no longer planned. Errors are
// returned for logging, like AddRoutes.
func (f Filter) SyncRoutes(old Filter) []error {
	prohibit, via := f.routePlan()
	var oldProhibit, oldVia []netip.Prefix
	if old.DNS.IsValid() {
		oldProhibit, oldVia = old.routePlan()
	}
	skip := func(prefix netip.Prefix) bool {
		return prefix.Addr().Is6() && !ipv6Available() // Nothing reaches IPv6 ranges then.
	}
	var errs []error
	for _, prefix := range via {
		if slices.Contains(oldVia, prefix) {
			continue
		}
		err := netlink.RouteAdd(f.viaRoute(prefix))
		if err != nil {
			errs = append(errs, fmt.Errorf("add route %s via %s: %w", prefix, f.Gateway, err))
		}
	}
	for _, prefix := range prohibit {
		if slices.Contains(oldProhibit, prefix) || skip(prefix) {
			continue
		}
		err := netlink.RouteAdd(prohibitRoute(prefix))
		if err != nil {
			errs = append(errs, fmt.Errorf("add prohibit route %s: %w", prefix, err))
		}
	}
	for _, prefix := range oldProhibit {
		if slices.Contains(prohibit, prefix) || skip(prefix) {
			continue
		}
		err := netlink.RouteDel(prohibitRoute(prefix))
		if err != nil {
			errs = append(errs, fmt.Errorf("remove prohibit route %s: %w", prefix, err))
		}
	}
	for _, prefix := range oldVia {
		if slices.Contains(via, prefix) {
			continue
		}
		err := netlink.RouteDel(old.viaRoute(prefix))
		if err != nil {
			errs = append(errs, fmt.Errorf("remove route %s via %s: %w", prefix, old.Gateway, err))
		}
	}
	return errs
}

// viaRoute returns the route of an exception through the gateway of the namespace.
func (f Filter) viaRoute(prefix netip.Prefix) *netlink.Route {
	return &netlink.Route{Dst: ipNet(prefix), Gw: f.Gateway.AsSlice(), Family: family(prefix)}
}

// prohibitRoute returns the route that rejects connections to prefix.
func prohibitRoute(prefix netip.Prefix) *netlink.Route {
	return &netlink.Route{Dst: ipNet(prefix), Type: unix.RTN_PROHIBIT, Family: family(prefix)}
}

// ipNet converts prefix for netlink.
func ipNet(prefix netip.Prefix) *net.IPNet {
	return &net.IPNet{IP: prefix.Addr().AsSlice(), Mask: net.CIDRMask(prefix.Bits(), prefix.Addr().BitLen())}
}

// family returns the netlink address family of prefix.
func family(prefix netip.Prefix) int {
	if prefix.Addr().Is4() {
		return netlink.FAMILY_V4
	}
	return netlink.FAMILY_V6
}

// Apply installs the filter in the network namespace of the calling process (which needs
// CAP_NET_ADMIN there) as an output chain: passt opens host sockets for the guest, so its
// outgoing packets are the guest's connections. This chain is what enforces the filter.
// A dropped TCP SYN does not fail connect (the kernel retransmits it until the timeout),
// so AddRoutes adds routes that fail connections at once. Applied again, it replaces the
// previous filter in one transaction: no packet passes unfiltered meanwhile.
func (f Filter) Apply() error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open nftables connection: %w", err)
	}

	// Add, delete and add again: the delete works whether the table exists or not, and the
	// batch is applied atomically.
	previous := &nftables.Table{Family: nftables.TableFamilyINet, Name: filterTable}
	conn.AddTable(previous)
	conn.DelTable(previous)
	table := conn.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: filterTable})
	policy := nftables.ChainPolicyAccept
	chain := conn.AddChain(&nftables.Chain{
		Name:     "output",
		Table:    table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookOutput,
		Priority: nftables.ChainPriorityFilter,
		Policy:   &policy,
	})
	for _, rule := range f.rules() {
		conn.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: ruleExprs(rule)})
	}

	err = conn.Flush()
	if err != nil {
		return fmt.Errorf("install nftables filter: %w", err)
	}
	return nil
}

// ruleExprs returns the nftables expressions of rule, like
// 'meta nfproto ipv4 ip daddr 10.0.0.0/8 drop'.
func ruleExprs(rule filterRule) []expr.Any {
	addr := rule.Prefix.Addr()
	family := byte(unix.NFPROTO_IPV4)
	offset := uint32(16) // Destination address in the IPv4 header.
	if addr.Is6() {
		family = unix.NFPROTO_IPV6
		offset = 24 // Destination address in the IPv6 header.
	}
	length := uint32(addr.BitLen() / 8)

	exprs := []expr.Any{
		&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{family}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: offset, Len: length},
	}
	if rule.Prefix.Bits() < addr.BitLen() {
		exprs = append(exprs, &expr.Bitwise{
			SourceRegister: 1,
			DestRegister:   1,
			Len:            length,
			Mask:           prefixMask(rule.Prefix),
			Xor:            make([]byte, length),
		})
	}
	verdict := expr.VerdictDrop
	if rule.Accept {
		verdict = expr.VerdictAccept
	}
	return append(exprs,
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: rule.Prefix.Masked().Addr().AsSlice()},
		&expr.Verdict{Kind: verdict},
	)
}

// prefixMask returns the network mask of prefix as bytes, e.g. ff 00 00 00 for a /8.
func prefixMask(prefix netip.Prefix) []byte {
	mask := make([]byte, prefix.Addr().BitLen()/8)
	for bit := range prefix.Bits() {
		mask[bit/8] |= 0x80 >> (bit % 8)
	}
	return mask
}

// ipv6Available reports whether the network namespace of the calling process has IPv6
// (/proc/sys/net shows the namespace of the reader).
func ipv6Available() bool {
	_, err := os.Stat("/proc/sys/net/ipv6")
	return err == nil
}
