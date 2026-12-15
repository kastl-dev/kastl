package egress

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/kastl-dev/kastl/internal/seed"
)

const (
	// dnsTTL is the time to live of synthesized answers: short, so a changed list or address
	// takes effect soon.
	dnsTTL = 60
	// dnsTimeout bounds answering one query.
	dnsTimeout = 10 * time.Second
	// maxDNSMessage bounds a DNS message (the 2-byte length prefix allows 64 KiB).
	maxDNSMessage = 65535
)

// ReadDNSFrame reads one DNS message with a 2-byte big-endian length prefix (as DNS over
// TCP), the framing of the guest's queries over vsock.
func ReadDNSFrame(r io.Reader) ([]byte, error) {
	var size [2]byte
	_, err := io.ReadFull(r, size[:])
	if err != nil {
		return nil, err
	}
	msg := make([]byte, binary.BigEndian.Uint16(size[:]))
	_, err = io.ReadFull(r, msg)
	if err != nil {
		return nil, fmt.Errorf("read DNS message: %w", err)
	}
	return msg, nil
}

// WriteDNSFrame writes msg with its 2-byte length prefix.
func WriteDNSFrame(w io.Writer, msg []byte) error {
	if len(msg) > maxDNSMessage {
		return fmt.Errorf("DNS message of %d bytes", len(msg))
	}
	frame := make([]byte, 2+len(msg))
	binary.BigEndian.PutUint16(frame, uint16(len(msg))) //nolint:gosec // Checked above.
	copy(frame[2:], msg)
	_, err := w.Write(frame)
	return err
}

// serveDNS answers the framed queries of one guest connection until it ends.
func (p *Proxy) serveDNS(conn net.Conn) {
	defer func() {
		_ = conn.Close() // Done with this connection.
	}()
	for {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Minute)) // Idle connections end.
		query, err := ReadDNSFrame(conn)
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), dnsTimeout)
		answer, err := p.answerDNS(ctx, query)
		cancel()
		if err != nil {
			p.guestLog.Logf("DNS: %v", err)
			return
		}
		err = WriteDNSFrame(conn, answer)
		if err != nil {
			return
		}
	}
}

// answerDNS answers a DNS query of the guest. A records of allowed names are resolved by
// the proxy; names that are not allowed get NXDOMAIN (and appear as blocked). The guest
// has no IPv6, so AAAA queries get an empty answer. Other types are forwarded in open mode
// and answered empty with a host list.
func (p *Proxy) answerDNS(ctx context.Context, query []byte) ([]byte, error) {
	var parser dnsmessage.Parser
	header, err := parser.Start(query)
	if err != nil {
		return nil, fmt.Errorf("parse query: %w", err)
	}
	question, err := parser.Question()
	if err != nil {
		return reply(header, nil, dnsmessage.RCodeFormatError, nil)
	}
	name := normalizeHost(question.Name.String())

	if !p.policy.Allowed(name) {
		if question.Type == dnsmessage.TypeA || question.Type == dnsmessage.TypeAAAA {
			p.status.blockedHost(name)
		}
		return reply(header, &question, dnsmessage.RCodeNameError, nil)
	}
	switch question.Type {
	case dnsmessage.TypeA:
		addrs, err := p.lookup(ctx, name)
		if err != nil {
			if isNotFound(err) {
				return reply(header, &question, dnsmessage.RCodeNameError, nil)
			}
			p.guestLog.Logf("resolve %s: %v", name, err)
			return reply(header, &question, dnsmessage.RCodeServerFailure, nil)
		}
		var records []netip.Addr
		for _, addr := range addrs {
			addr = addr.Unmap()
			if !addr.Is4() {
				continue
			}
			if addr == guestOwnAddress() && !p.policy.Open() {
				// The guest would connect to itself. Only a kastl VM in proxy mode has this
				// address, i.e. the name is a server on the host of a nested kastl (the
				// end-to-end tests in the development VM): the proxy connects by name anyway.
				addr = ipv6OnlyStandIn()
			}
			records = append(records, addr)
		}
		if len(records) == 0 && len(addrs) > 0 && !p.policy.Open() {
			// Only IPv6 addresses, but the guest has no IPv6: with a host list the proxy
			// connects by name whatever address the guest uses, so a stand-in will do.
			records = []netip.Addr{ipv6OnlyStandIn()}
		}
		return reply(header, &question, dnsmessage.RCodeSuccess, records)
	case dnsmessage.TypeAAAA:
		return reply(header, &question, dnsmessage.RCodeSuccess, nil)
	}
	if p.policy.Open() {
		return p.forwardDNS(ctx, query)
	}
	return reply(header, &question, dnsmessage.RCodeSuccess, nil)
}

// reply builds the answer to a query with the given code and A records.
func reply(query dnsmessage.Header, question *dnsmessage.Question, code dnsmessage.RCode, addrs []netip.Addr) ([]byte, error) {
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:                 query.ID,
		Response:           true,
		OpCode:             query.OpCode,
		RecursionDesired:   query.RecursionDesired,
		RecursionAvailable: true,
		RCode:              code,
	})
	builder.EnableCompression()
	if question != nil {
		err := builder.StartQuestions()
		if err != nil {
			return nil, fmt.Errorf("build answer: %w", err)
		}
		err = builder.Question(*question)
		if err != nil {
			return nil, fmt.Errorf("build answer: %w", err)
		}
		err = builder.StartAnswers()
		if err != nil {
			return nil, fmt.Errorf("build answer: %w", err)
		}
		for _, addr := range addrs {
			err = builder.AResource(dnsmessage.ResourceHeader{
				Name:  question.Name,
				Class: dnsmessage.ClassINET,
				TTL:   dnsTTL,
			}, dnsmessage.AResource{A: addr.As4()})
			if err != nil {
				return nil, fmt.Errorf("build answer: %w", err)
			}
		}
	}
	msg, err := builder.Finish()
	if err != nil {
		return nil, fmt.Errorf("build answer: %w", err)
	}
	return msg, nil
}

// forwardDNS sends a query unchanged to the resolver of the namespace (open mode): over
// UDP, and over TCP if the answer was truncated.
func (p *Proxy) forwardDNS(ctx context.Context, query []byte) ([]byte, error) {
	answer, err := p.forwardDNSUDP(ctx, query)
	if err != nil {
		return nil, err
	}
	var parser dnsmessage.Parser
	header, err := parser.Start(answer)
	if err == nil && !header.Truncated {
		return answer, nil
	}
	return p.forwardDNSTCP(ctx, query)
}

// forwardDNSUDP sends a query over UDP.
func (p *Proxy) forwardDNSUDP(ctx context.Context, query []byte) ([]byte, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "udp", p.spec.DNSServer)
	if err != nil {
		return nil, fmt.Errorf("forward query: %w", err)
	}
	defer func() {
		_ = conn.Close() // One query per socket.
	}()
	deadline, ok := ctx.Deadline()
	if ok {
		_ = conn.SetDeadline(deadline) // Best effort; the context bounds it too.
	}
	_, err = conn.Write(query)
	if err != nil {
		return nil, fmt.Errorf("forward query: %w", err)
	}
	buf := make([]byte, maxDNSMessage)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, fmt.Errorf("forward query: %w", err)
	}
	return buf[:n], nil
}

// forwardDNSTCP sends a query over TCP.
func (p *Proxy) forwardDNSTCP(ctx context.Context, query []byte) ([]byte, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", p.spec.DNSServer)
	if err != nil {
		return nil, fmt.Errorf("forward query: %w", err)
	}
	defer func() {
		_ = conn.Close() // One query per connection.
	}()
	deadline, ok := ctx.Deadline()
	if ok {
		_ = conn.SetDeadline(deadline) // Best effort; the context bounds it too.
	}
	err = WriteDNSFrame(conn, query)
	if err != nil {
		return nil, fmt.Errorf("forward query: %w", err)
	}
	answer, err := ReadDNSFrame(conn)
	if err != nil {
		return nil, fmt.Errorf("forward query: %w", err)
	}
	return answer, nil
}

// isNotFound reports whether a lookup failed because the name does not exist.
func isNotFound(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

// guestOwnAddress is the guest's own address in proxy mode (seed.GuestProxyAddress).
func guestOwnAddress() netip.Addr {
	return netip.MustParseAddr(seed.GuestProxyAddress)
}

// ipv6OnlyStandIn is the A record of allowed names whose addresses the guest cannot use
// (with a host list): names that have only IPv6 addresses, or the guest's own address.
// 198.51.100.1 (TEST-NET-2, never a real destination): the guest's connection to it reaches
// the proxy like any other, which connects to the name itself.
func ipv6OnlyStandIn() netip.Addr {
	return netip.AddrFrom4([4]byte{198, 51, 100, 1})
}
