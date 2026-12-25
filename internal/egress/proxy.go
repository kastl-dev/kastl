package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kastl-dev/kastl/internal/config"
)

const (
	// connectHeaderLimit bounds the first line of a guest connection.
	connectHeaderLimit = 64
	// peekTimeout bounds waiting for the guest's ClientHello or request head.
	peekTimeout = 15 * time.Second
	// dialTimeout bounds connecting to a destination.
	dialTimeout = 15 * time.Second
)

// Proxy is the egress proxy of one VM.
type Proxy struct {
	spec   Spec
	policy Policy
	status *statusRecorder
	// guestLog limits the log lines the guest can trigger.
	guestLog *GuestLog

	resolver *net.Resolver
	// credentials are the credentials by host (normalized).
	credentials map[string][]*credentialState
	// logins are the adapters of login credentials by credential name.
	logins map[string]loginAdapter
	// byName are all credentials by name.
	byName map[string]*credentialState

	ca        *CA
	transport *http.Transport
	mitm      *mitmServer
	plain     *plainServer

	// refresh asks the daemon to fetch a credential again (set by the control server).
	refreshMu   sync.Mutex
	refresh     func(name string)
	lastRefresh map[string]time.Time
}

// NewProxy prepares the proxy of spec (without listening).
func NewProxy(spec Spec) (*Proxy, error) {
	p := &Proxy{
		spec:        spec,
		status:      newStatusRecorder(spec.StatusFile),
		credentials: map[string][]*credentialState{},
		logins:      map[string]loginAdapter{},
		byName:      map[string]*credentialState{},
		lastRefresh: map[string]time.Time{},
		guestLog:    NewGuestLog(logf),
	}
	p.resolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, spec.DNSServer)
		},
	}
	p.policy = Policy{Lists: spec.Hosts}
	for _, credential := range spec.Credentials {
		state := &credentialState{Credential: credential}
		if credential.Registry {
			state.registry = newRegistryTokens(credential.Name)
		}
		p.byName[credential.Name] = state
		for _, host := range credential.Hosts {
			host = normalizeHost(host)
			p.credentials[host] = append(p.credentials[host], state)
			if !slices.Contains(p.policy.Always, host) {
				p.policy.Always = append(p.policy.Always, host)
			}
		}
	}

	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	if spec.TestRootCA != "" {
		data, err := os.ReadFile(spec.TestRootCA)
		if err != nil {
			return nil, fmt.Errorf("read test root CA: %w", err)
		}
		if !roots.AppendCertsFromPEM(data) {
			return nil, fmt.Errorf("test root CA %s: no certificate", spec.TestRootCA)
		}
	}
	p.transport = &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			return p.dial(ctx, host, port)
		},
		TLSClientConfig:       &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		DisableCompression:    true,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   dialTimeout,
		ExpectContinueTimeout: time.Second,
	}

	p.plain = newPlainServer(p)

	if len(spec.Credentials) > 0 {
		p.ca, err = LoadCA(spec.CACert, spec.CAKey)
		if err != nil {
			return nil, err
		}
		client := &http.Client{
			Transport: p.transport, Timeout: time.Minute,
			// A redirect would take the real tokens (Go repeats the body after a 307 or 308) to
			// a host that is not the credential's.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		for _, credential := range spec.Credentials {
			if credential.Login {
				login := p.newLogin(credential, client)
				p.logins[credential.Name] = login
				login.start()
				continue
			}
			p.status.credential(credential.Name, CredentialWaiting, "")
		}
		p.mitm = newMITMServer(p)
	}
	return p, nil
}

// newLogin returns the adapter of a login credential; client connects to its hosts.
func (p *Proxy) newLogin(credential Credential, client *http.Client) loginAdapter {
	store := NewTokenStore(p.spec.TokenDir, credential.Service)
	if credential.Service == config.ServiceCodex {
		return &codexLogin{loginState: loginState{
			name: credential.Name, store: store, client: client, status: p.status, log: p.guestLog,
			hint: "run codex login in the VM",
		}}
	}
	login := &claudeLogin{loginState: loginState{
		name: credential.Name, store: store, client: client, status: p.status, log: p.guestLog,
		hint: "run claude in the VM and log in with /login",
	}}
	login.askProfile = slices.ContainsFunc(credential.Hosts, func(host string) bool {
		return normalizeHost(host) == claudeProfileHost
	})
	return login
}

// ServeConnect handles the connections of the guest from ln (one per guest TCP connection)
// until ln is closed.
func (p *Proxy) ServeConnect(ln net.Listener) {
	p.serveListener(ln, p.handleConnect)
}

// ServeDNS handles the DNS connections of the guest from ln until ln is closed.
func (p *Proxy) ServeDNS(ln net.Listener) {
	p.serveListener(ln, p.serveDNS)
}

// serveListener hands the connections of ln to handle until ln is closed. Other accept
// errors (out of file descriptors after a burst of guest connections) are logged and
// retried after acceptRetry: returning would leave the guest without network while the
// proxy process keeps running.
func (p *Proxy) serveListener(ln net.Listener, handle func(net.Conn)) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			p.guestLog.Logf("accept: %v", err)
			time.Sleep(acceptRetry)
			continue
		}
		go handle(conn)
	}
}

// acceptRetry is the pause after a failed accept.
const acceptRetry = 100 * time.Millisecond

// ConnectHeader is the first line the agent sends on a connection: the original
// destination of the guest's TCP connection.
func ConnectHeader(dst netip.AddrPort) string {
	return "CONNECT " + dst.String() + "\n"
}

// readConnectHeader reads the ConnectHeader.
func readConnectHeader(r *bufio.Reader) (netip.AddrPort, error) {
	var line []byte
	for len(line) <= connectHeaderLimit {
		b, err := r.ReadByte()
		if err != nil {
			return netip.AddrPort{}, fmt.Errorf("read connect header: %w", err)
		}
		if b == '\n' {
			target, ok := strings.CutPrefix(string(line), "CONNECT ")
			if !ok {
				return netip.AddrPort{}, fmt.Errorf("bad connect header %q", line)
			}
			dst, err := netip.ParseAddrPort(target)
			if err != nil {
				return netip.AddrPort{}, fmt.Errorf("bad connect header: %w", err)
			}
			return dst, nil
		}
		line = append(line, b)
	}
	return netip.AddrPort{}, errors.New("connect header too long")
}

// handleConnect decides about one guest connection: by the HTTP Host (port 80) or the TLS
// server name (other ports) it is refused, connected to the named host, or (credential
// hosts on 443) terminated to inject the credential. The destination address the guest
// chose counts only in open mode for connections without a name.
func (p *Proxy) handleConnect(conn net.Conn) {
	r := bufio.NewReaderSize(conn, maxPeek)
	_ = conn.SetReadDeadline(time.Now().Add(peekTimeout)) // Lifted below.
	dst, err := readConnectHeader(r)
	if err != nil {
		p.guestLog.Logf("%v", err)
		_ = conn.Close() // Nothing to answer.
		return
	}
	guest := &bufferedConn{Conn: conn, r: r}
	port := strconv.Itoa(int(dst.Port()))

	// Open mode: connections go where the guest wanted, as without the proxy (names from
	// /etc/hosts, any protocol on port 80), without waiting for a first message on ports
	// other than 443 (server-first protocols such as SSH). Only 443 is looked at: TLS to a
	// credential host is terminated.
	if p.policy.Open() && dst.Port() != 443 {
		_ = conn.SetReadDeadline(time.Time{}) // Back to blocking reads.
		p.connect(guest, dst.Addr().String(), port, dst.String())
		return
	}

	if dst.Port() == 80 {
		// Every request is checked (plainServer), not just the first of the connection.
		_ = conn.SetReadDeadline(time.Time{}) // The server sets its own timeouts.
		p.plain.serve(guest)
		return
	}

	name, err := peekServerName(r)
	_ = conn.SetReadDeadline(time.Time{}) // Back to blocking reads.
	if err != nil || name == "" {
		if p.policy.Open() {
			p.connect(guest, dst.Addr().String(), port, dst.String())
			return
		}
		what := "no TLS server name"
		if errors.Is(err, errNotTLS) {
			what = "not TLS"
		}
		p.status.blockedHost(fmt.Sprintf("%s (%s)", dst, what))
		_ = guest.Close() // Without a name there is nothing to check against the list.
		return
	}
	name = normalizeHost(name)
	if dst.Port() == 443 && len(p.credentials[name]) > 0 && p.mitm != nil {
		p.mitm.serve(guest, name)
		return
	}
	if p.policy.Open() {
		p.connect(guest, dst.Addr().String(), port, dst.String())
		return
	}
	if !p.policy.Allowed(name) {
		p.status.blockedHost(name)
		_ = guest.Close() // TLS leaves no way to explain; kastl status shows the host.
		return
	}
	p.connect(guest, name, port, name+":"+port)
}

// connect dials host:port and pipes the guest connection to it.
func (p *Proxy) connect(guest net.Conn, host, port, what string) {
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	upstream, err := p.dial(ctx, host, port)
	cancel()
	if err != nil {
		p.guestLog.Logf("connect %s: %v", what, err)
		_ = guest.Close() // The guest sees a closed connection.
		return
	}
	pipe(guest, upstream)
}

// dial connects to host:port: test addresses, an IP address as is, or the addresses the
// proxy resolves (never one the guest chose for a name).
func (p *Proxy) dial(ctx context.Context, host, port string) (net.Conn, error) {
	dialer := net.Dialer{Resolver: p.resolver, KeepAlive: 30 * time.Second}
	addrs, ok := p.spec.TestHosts[normalizeHost(host)]
	if !ok {
		return dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	}
	var errs []error
	for _, addr := range addrs {
		target := net.JoinHostPort(addr.Addr().String(), port)
		if addr.Port() != 0 {
			target = addr.String()
		}
		conn, err := dialer.DialContext(ctx, "tcp", target)
		if err == nil {
			return conn, nil
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

// lookup resolves host to addresses: test addresses or the resolver of the namespace.
func (p *Proxy) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	testAddrs, ok := p.spec.TestHosts[host]
	if ok {
		addrs := make([]netip.Addr, 0, len(testAddrs))
		for _, addr := range testAddrs {
			addrs = append(addrs, addr.Addr())
		}
		return addrs, nil
	}
	return p.resolver.LookupNetIP(ctx, "ip", host)
}

// pipe copies between a and b in both directions until both are done, passing half-closes
// on, then closes both.
func pipe(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	copyHalf := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src) // Ends with either side; errors end the connection anyway.
		closeWrite(dst)
	}
	go copyHalf(a, b)
	go copyHalf(b, a)
	wg.Wait()
	_ = a.Close() // Both directions are done.
	_ = b.Close() // Likewise; a close error changes nothing for the guest.
}

// closeWrite half-closes conn if it supports that, else closes it.
func closeWrite(conn net.Conn) {
	closer, ok := conn.(interface{ CloseWrite() error })
	if ok {
		_ = closer.CloseWrite() // The peer sees EOF; a failure means it is gone.
		return
	}
	_ = conn.Close() // No half-close: end the connection.
}

// setRefresh sets the function that asks the daemon for a credential again.
func (p *Proxy) setRefresh(refresh func(name string)) {
	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()
	p.refresh = refresh
}

// requestRefresh asks the daemon to fetch credential name again (after a 401), at most
// once a minute per credential.
func (p *Proxy) requestRefresh(name string) {
	p.refreshMu.Lock()
	refresh := p.refresh
	if refresh == nil || time.Since(p.lastRefresh[name]) < time.Minute {
		p.refreshMu.Unlock()
		return
	}
	p.lastRefresh[name] = time.Now()
	p.refreshMu.Unlock()
	// Sent without the lock: a slow control socket delays only this answer.
	refresh(name)
}

// setSecret stores a secret (or the error fetching it) from the daemon.
func (p *Proxy) setSecret(name, secret, errText string) error {
	state, ok := p.byName[name]
	if !ok || state.Login {
		return fmt.Errorf("unknown credential %q", name)
	}
	state.set(secret, errText)
	current, lastErr := state.current()
	switch {
	case lastErr != "" && current == "":
		p.status.credential(name, CredentialFailed, lastErr)
	case lastErr != "":
		p.status.credential(name, CredentialReady, "refresh failed: "+lastErr)
	default:
		p.status.credential(name, CredentialReady, "")
	}
	return nil
}
