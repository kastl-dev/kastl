package agent

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"time"
	"unsafe"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/mdlayher/vsock"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/egress"
	"github.com/kastl-dev/kastl/internal/seed"
	kastlvsock "github.com/kastl-dev/kastl/internal/vsock"
)

// Proxy mode (seed.Egress): the VM has no network device. The agent creates the interface
// egressLink with an address and default route (seed.GuestProxyPrefix), so programs (and rootless
// podman's pasta) see an ordinary network, and redirects with nftables every outgoing TCP
// connection to its transparent listener and every DNS query to its DNS server. Both go
// over vsock to the egress proxy on the host, which decides what may pass. Packets that
// are not redirected (other UDP, ICMP) reach the interface and are discarded.
const (
	// egressLink is the TUN interface of proxy mode.
	egressLink = "kastl0"
	// egressTable is the nftables table of the redirects.
	egressTable = "kastl-egress"
	// transparentPort is the port of the transparent listener (on all addresses: REDIRECT
	// maps to 127.0.0.1 for local programs and to the interface address for containers).
	transparentPort = 15001
	// egressDialTimeout bounds connecting to the proxy over vsock.
	egressDialTimeout = 10 * time.Second
	// dnsQueryTimeout bounds answering one DNS query.
	dnsQueryTimeout = 15 * time.Second
)

// setupEgressNetwork configures proxy mode and starts its listeners.
func setupEgressNetwork(logger *slog.Logger) error {
	tun, err := createTUN(egressLink)
	if err != nil {
		return err
	}
	// Discard what is not redirected; the kernel would drop it once the queue is full anyway.
	go func() {
		_, _ = io.Copy(io.Discard, tun) // Runs as long as the VM.
	}()
	link, err := netlink.LinkByName(egressLink)
	if err != nil {
		return fmt.Errorf("find %s: %w", egressLink, err)
	}
	addr, err := netlink.ParseAddr(seed.GuestProxyPrefix)
	if err != nil {
		return fmt.Errorf("parse guest address: %w", err)
	}
	err = netlink.AddrAdd(link, addr)
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("add address to %s: %w", egressLink, err)
	}
	err = netlink.LinkSetUp(link)
	if err != nil {
		return fmt.Errorf("bring up %s: %w", egressLink, err)
	}
	route := &netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP(seed.GuestProxyGateway)}
	err = netlink.RouteAdd(route)
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("add default route: %w", err)
	}

	err = installEgressRedirects()
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp4", ":"+strconv.Itoa(transparentPort))
	if err != nil {
		return fmt.Errorf("listen for redirected connections: %w", err)
	}
	go serveTransparent(logger, ln)

	dnsAddr := net.JoinHostPort(seed.GuestProxyAddress, "53")
	udp, err := net.ListenPacket("udp4", dnsAddr)
	if err != nil {
		return fmt.Errorf("listen for DNS: %w", err)
	}
	go serveDNSUDP(logger, udp)
	tcp, err := net.Listen("tcp4", dnsAddr)
	if err != nil {
		return fmt.Errorf("listen for DNS over TCP: %w", err)
	}
	go serveDNSTCP(logger, tcp)

	err = writeResolvConf(seed.GuestProxyAddress)
	if err != nil {
		return err
	}
	logger.Info("network through the egress proxy", "interface", egressLink, "address", seed.GuestProxyPrefix)
	return nil
}

// createTUN creates the TUN interface name and returns its file.
func createTUN(name string) (*os.File, error) {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open /dev/net/tun: %w", err)
	}
	ifreq, err := unix.NewIfreq(name)
	if err != nil {
		_ = unix.Close(fd) // The name error is the one to report.
		return nil, fmt.Errorf("TUN %s: %w", name, err)
	}
	ifreq.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)
	err = unix.IoctlIfreq(fd, unix.TUNSETIFF, ifreq)
	if err != nil {
		_ = unix.Close(fd) // The ioctl error is the one to report.
		return nil, fmt.Errorf("create TUN %s: %w", name, err)
	}
	return os.NewFile(uintptr(fd), "/dev/net/tun"), nil
}

// installEgressRedirects installs the nftables redirects of proxy mode:
//
//	output:             oifname != "kastl0" return
//	output, prerouting: ip daddr 127.0.0.0/8 return; ip daddr 192.0.2.15 return
//	                    udp/tcp dport 53 dnat to 192.0.2.15:53
//	                    meta l4proto tcp redirect to :15001
//
// prerouting covers rootful containers (bridges); it leaves private destinations alone
// there, which are the containers' own networks.
func installEgressRedirects() error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("open nftables connection: %w", err)
	}
	previous := &nftables.Table{Family: nftables.TableFamilyIPv4, Name: egressTable}
	conn.AddTable(previous)
	conn.DelTable(previous)
	table := conn.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: egressTable})
	guest := netip.MustParseAddr(seed.GuestProxyAddress)
	for _, hook := range []*nftables.ChainHook{nftables.ChainHookOutput, nftables.ChainHookPrerouting} {
		chain := conn.AddChain(&nftables.Chain{
			Name:     "redirect-" + strconv.Itoa(int(*hook)),
			Table:    table,
			Type:     nftables.ChainTypeNAT,
			Hooknum:  hook,
			Priority: nftables.ChainPriorityNATDest,
		})
		if hook == nftables.ChainHookOutput {
			// The route is chosen before the output hook: whatever does not leave through
			// kastl0 (loopback, container bridges, other local networks) stays local.
			conn.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: []expr.Any{
				&expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1},
				&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: interfaceName(egressLink)},
				&expr.Verdict{Kind: expr.VerdictReturn},
			}})
		}
		skip := []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.PrefixFrom(guest, 32)}
		if hook == nftables.ChainHookPrerouting {
			skip = append(skip,
				netip.MustParsePrefix("10.0.0.0/8"),
				netip.MustParsePrefix("172.16.0.0/12"),
				netip.MustParsePrefix("192.168.0.0/16"))
		}
		for _, prefix := range skip {
			conn.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: append(daddrExprs(prefix), &expr.Verdict{Kind: expr.VerdictReturn})})
		}
		for _, proto := range []byte{unix.IPPROTO_UDP, unix.IPPROTO_TCP} {
			conn.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: []expr.Any{
				&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{proto}},
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: bigEndian16(53)},
				&expr.Immediate{Register: 1, Data: guest.AsSlice()},
				&expr.Immediate{Register: 2, Data: bigEndian16(53)},
				&expr.NAT{Type: expr.NATTypeDestNAT, Family: unix.NFPROTO_IPV4, RegAddrMin: 1, RegProtoMin: 2, Specified: true},
			}})
		}
		conn.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: []expr.Any{
			&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_TCP}},
			&expr.Immediate{Register: 1, Data: bigEndian16(transparentPort)},
			&expr.Redir{RegisterProtoMin: 1, RegisterProtoMax: 1},
		}})
	}
	err = conn.Flush()
	if err != nil {
		return fmt.Errorf("install egress redirects: %w", err)
	}
	return nil
}

// daddrExprs matches an IPv4 destination prefix.
func daddrExprs(prefix netip.Prefix) []expr.Any {
	mask := net.CIDRMask(prefix.Bits(), 32)
	return []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: mask, Xor: make([]byte, 4)},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: prefix.Masked().Addr().AsSlice()},
	}
}

// bigEndian16 returns v in network byte order.
func bigEndian16(v uint16) []byte {
	return binary.BigEndian.AppendUint16(nil, v)
}

// serveTransparent forwards each redirected connection to the egress proxy with its
// original destination.
func serveTransparent(logger *slog.Logger, ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			logger.Error("accept redirected connection", "err", err)
			time.Sleep(100 * time.Millisecond) // EMFILE and the like.
			continue
		}
		go forwardTransparent(logger, conn)
	}
}

// forwardTransparent sends one redirected connection to the proxy.
func forwardTransparent(logger *slog.Logger, conn net.Conn) {
	dst, err := originalDestination(conn)
	if err != nil {
		logger.Warn("redirected connection without original destination", "err", err)
		_ = conn.Close() // Cannot be forwarded.
		return
	}
	proxy, err := dialHost(seed.EgressConnectPort)
	if err != nil {
		logger.Warn("egress proxy not reachable", "err", err)
		_ = conn.Close() // The program sees a closed connection.
		return
	}
	_, err = proxy.Write([]byte(egress.ConnectHeader(dst)))
	if err != nil {
		_ = proxy.Close() // Gone.
		_ = conn.Close()  // The guest sees a closed connection; nothing to report.
		return
	}
	kastlvsock.Pipe(conn, proxy)
}

// originalDestination returns the destination of a redirected connection before the
// redirect (SO_ORIGINAL_DST of conntrack).
func originalDestination(conn net.Conn) (netip.AddrPort, error) {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return netip.AddrPort{}, errors.New("not a TCP connection")
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return netip.AddrPort{}, err
	}
	var addr unix.RawSockaddrInet4
	var sockErr error
	err = raw.Control(func(fd uintptr) {
		size := uint32(unix.SizeofSockaddrInet4)
		_, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, fd, unix.SOL_IP, unix.SO_ORIGINAL_DST,
			uintptr(unsafe.Pointer(&addr)), uintptr(unsafe.Pointer(&size)), 0)
		if errno != 0 {
			sockErr = errno
		}
	})
	if err != nil {
		return netip.AddrPort{}, err
	}
	if sockErr != nil {
		return netip.AddrPort{}, fmt.Errorf("SO_ORIGINAL_DST: %w", sockErr)
	}
	port := binary.BigEndian.Uint16((*[2]byte)(unsafe.Pointer(&addr.Port))[:])
	return netip.AddrPortFrom(netip.AddrFrom4(addr.Addr), port), nil
}

// dialHost connects to a vsock port of the host.
func dialHost(port uint32) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
	}
	done := make(chan result, 1)
	go func() {
		conn, err := vsock.Dial(vsock.Host, port, nil)
		done <- result{conn, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, fmt.Errorf("connect to host port %d: %w", port, r.err)
		}
		return r.conn, nil
	case <-time.After(egressDialTimeout):
		go func() {
			r := <-done
			if r.conn != nil {
				_ = r.conn.Close() // Too late.
			}
		}()
		return nil, fmt.Errorf("connect to host port %d: timeout", port)
	}
}

// queryProxy sends one DNS query to the egress proxy and returns the answer.
func queryProxy(query []byte) ([]byte, error) {
	conn, err := dialHost(seed.EgressDNSPort)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = conn.Close() // One query per connection.
	}()
	_ = conn.SetDeadline(time.Now().Add(dnsQueryTimeout)) // Best effort.
	err = egress.WriteDNSFrame(conn, query)
	if err != nil {
		return nil, err
	}
	return egress.ReadDNSFrame(conn)
}

// serveDNSUDP answers DNS queries over UDP through the proxy.
func serveDNSUDP(logger *slog.Logger, pc net.PacketConn) {
	buf := make([]byte, 65535)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			logger.Error("read DNS query", "err", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		query := append([]byte(nil), buf[:n]...)
		go func() {
			answer, err := queryProxy(query)
			if err != nil {
				logger.Warn("DNS query", "err", err)
				return // The resolver retries.
			}
			if len(answer) > 512 && !hasEDNS(query) {
				answer = truncateDNS(answer)
			}
			_, _ = pc.WriteTo(answer, from) // The client may have given up.
		}()
	}
}

// serveDNSTCP answers DNS queries over TCP through the proxy.
func serveDNSTCP(logger *slog.Logger, ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			logger.Error("accept DNS connection", "err", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go func() {
			defer func() {
				_ = conn.Close() // Done.
			}()
			for {
				_ = conn.SetReadDeadline(time.Now().Add(time.Minute)) // Idle connections end.
				query, err := egress.ReadDNSFrame(conn)
				if err != nil {
					return
				}
				answer, err := queryProxy(query)
				if err != nil {
					logger.Warn("DNS query", "err", err)
					return
				}
				err = egress.WriteDNSFrame(conn, answer)
				if err != nil {
					return
				}
			}
		}()
	}
}

// hasEDNS reports whether a query carries an OPT record (larger UDP answers allowed); a
// rough check of the additional count is enough here.
func hasEDNS(query []byte) bool {
	return len(query) >= 12 && binary.BigEndian.Uint16(query[10:12]) > 0
}

// truncateDNS returns the header and question of answer with the TC bit set, so the
// resolver repeats the query over TCP.
func truncateDNS(answer []byte) []byte {
	if len(answer) < 12 {
		return answer
	}
	// Keep the header with zero answer/authority/additional counts and the question.
	end := 12
	questions := int(binary.BigEndian.Uint16(answer[4:6]))
	for range questions {
		for end < len(answer) && answer[end] != 0 {
			if answer[end]&0xc0 == 0xc0 {
				end++
				break
			}
			end += int(answer[end]) + 1
		}
		end += 1 + 4 // Terminating zero, type and class.
	}
	if end > len(answer) {
		end = 12
		questions = 0
	}
	out := append([]byte(nil), answer[:end]...)
	out[2] |= 0x02                                          // TC
	binary.BigEndian.PutUint16(out[4:6], uint16(questions)) //nolint:gosec // At most 65535.
	clear(out[6:12])
	return out
}

// writeResolvConf points the resolver to nameserver.
func writeResolvConf(nameserver string) error {
	// resolv.conf may be a dangling symlink in container images.
	err := os.Remove("/etc/resolv.conf")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove /etc/resolv.conf: %w", err)
	}
	return writeFile("/etc/resolv.conf", "nameserver "+nameserver+"\n", 0o644)
}

// serveHostPorts listens on HostAliasAddress for each host port and forwards the
// connections over vsock to the daemon, which connects to the port on the host's loopback.
func serveHostPorts(logger *slog.Logger, ports []int) []string {
	var warnings []string
	for _, port := range ports {
		ln, err := net.Listen("tcp4", net.JoinHostPort(seed.HostAliasAddress, strconv.Itoa(port)))
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("host port %d: %v", port, err))
			continue
		}
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					logger.Error("accept host port connection", "port", port, "err", err)
					time.Sleep(100 * time.Millisecond)
					continue
				}
				go forwardHostPort(logger, conn, port)
			}
		}()
	}
	if len(ports) > 0 {
		logger.Info("host ports", "address", seed.HostAlias, "ports", ports)
	}
	return warnings
}

// forwardHostPort sends one connection to the host port.
func forwardHostPort(logger *slog.Logger, conn net.Conn, port int) {
	host, err := dialHost(seed.HostPortsPort)
	if err != nil {
		logger.Warn("host ports not reachable", "err", err)
		_ = conn.Close() // The program sees a closed connection.
		return
	}
	_, err = fmt.Fprintf(host, "PORT %d\n", port)
	if err != nil {
		_ = host.Close() // Gone.
		_ = conn.Close() // The guest sees a closed connection; nothing to report.
		return
	}
	kastlvsock.Pipe(conn, host)
}

// interfaceName returns name as nftables compares interface names (NUL-padded to IFNAMSIZ).
func interfaceName(name string) []byte {
	data := make([]byte, unix.IFNAMSIZ)
	copy(data, name)
	return data
}
