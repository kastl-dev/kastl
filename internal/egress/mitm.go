package egress

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/textproto"
	"strings"
	"sync"
	"time"
)

// mitmServer terminates the guest's TLS connections to credential hosts with a certificate
// of the VM's CA and forwards the requests with the placeholders replaced by the secrets.
type mitmServer struct {
	proxy  *Proxy
	server *http.Server
	ln     *chanListener
}

// newMITMServer starts the HTTP server of p's terminated connections.
func newMITMServer(p *Proxy) *mitmServer {
	m := &mitmServer{proxy: p, ln: newChanListener()}
	reverse := &httputil.ReverseProxy{
		Rewrite:        m.rewrite,
		Transport:      &maskingTransport{base: p.transport, mitm: m},
		FlushInterval:  -1, // Stream (server-sent events of the APIs).
		ModifyResponse: m.modifyResponse,
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			p.guestLog.Logf("forward %s%s: %v", req.Host, req.URL.Path, err)
			http.Error(w, "kastl egress proxy: "+err.Error(), http.StatusBadGateway)
		},
		ErrorLog: log.New(p.guestLog, "", 0),
	}
	m.server = &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { m.handle(w, req, reverse) }),
		ReadHeaderTimeout: time.Minute,
		IdleTimeout:       5 * time.Minute,
		ErrorLog:          log.New(p.guestLog, "", 0),
	}
	go func() {
		_ = m.server.Serve(m.ln) // Ends with the process.
	}()
	return m
}

// serve terminates TLS on guest for host and hands the connection to the HTTP server.
func (m *mitmServer) serve(guest net.Conn, host string) {
	conn := tls.Server(guest, &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2", "http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			return m.proxy.ca.Leaf(host)
		},
	})
	m.ln.push(conn)
}

// handle checks that a request goes to the host of its connection and serves it.
func (m *mitmServer) handle(w http.ResponseWriter, req *http.Request, reverse *httputil.ReverseProxy) {
	if req.TLS == nil {
		http.Error(w, "kastl egress proxy: not TLS", http.StatusBadRequest)
		return
	}
	sni := normalizeHost(req.TLS.ServerName)
	host := req.Host
	hostOnly, port, err := net.SplitHostPort(host)
	if err == nil {
		host = hostOnly
		if port != "443" {
			http.Error(w, "kastl egress proxy: port does not match the connection", http.StatusMisdirectedRequest)
			return
		}
	}
	if normalizeHost(host) != sni {
		// A request for another host on this connection would get that host the secret.
		http.Error(w, "kastl egress proxy: host does not match the connection", http.StatusMisdirectedRequest)
		return
	}
	for _, state := range m.proxy.credentials[sni] {
		login, ok := m.proxy.logins[state.Name]
		if ok && login.handle(w, req, sni) {
			return
		}
	}
	var requestMasks []mask
	injected := false
	upgradeStatus := http.StatusNotImplemented
	for _, state := range m.proxy.credentials[sni] {
		if !containsPlaceholder(req.Header, state.headers(), state.Placeholder) {
			continue
		}
		login, ok := m.proxy.logins[state.Name]
		if ok {
			if !login.permits(req, sni) {
				m.proxy.guestLog.Logf("credential %s: not used for %s %s%s", state.Name, req.Method, sni, req.URL.Path)
				http.Error(w, fmt.Sprintf("kastl egress proxy: the login of credential %s is not used for this path.",
					state.Name), http.StatusForbidden)
				return
			}
			upgradeStatus = login.upgradeStatus()
		}
		secret, err := m.proxy.secret(state)
		if err != nil {
			// The error stays on the host (kastl status): it may name host paths or carry
			// the output of the credential command.
			m.proxy.guestLog.Logf("credential %s: %v", state.Name, err)
			if !state.Login {
				// Needed now: the daemon may fetch it before its next retry is due (it limits
				// how often on its own).
				m.proxy.requestRefresh(state.Name)
			}
			http.Error(w, fmt.Sprintf("kastl egress proxy: credential %s is not available.\n"+
				"See kastl status on the host.\n", state.Name), http.StatusServiceUnavailable)
			return
		}
		_, encoded := replaceInHeaders(req.Header, state.headers(), state.Placeholder, secret)
		if login != nil {
			login.setAccount(req.Header)
		}
		// The secret sent is masked in the answer even if the daemon replaces it meanwhile.
		requestMasks = append(requestMasks, mask{secret: secret, placeholder: state.Placeholder})
		requestMasks = append(requestMasks, encoded...)
		injected = true
		m.proxy.status.used(state.Name)
		if state.registry != nil {
			match := state.registry.isRealm(sni, req.URL.Path, req.URL.Query())
			if match != realmNone {
				// The secret buys a registry token here: its answer is swapped.
				req = req.WithContext(context.WithValue(req.Context(), realmKey{},
					realmAnswer{registry: state.registry, match: match}))
			}
		}
	}
	for _, state := range m.proxy.credentials[sni] {
		if state.registry == nil {
			continue
		}
		tokenMasks := state.registry.inject(req.Header, state.headers(), time.Now())
		if len(tokenMasks) > 0 {
			requestMasks = append(requestMasks, tokenMasks...)
			injected = true
			m.proxy.status.used(state.Name)
		}
	}
	if injected && req.Header.Get("Upgrade") != "" {
		// An upgraded connection (WebSocket) is a raw stream the proxy does not mask; the
		// server could send the secret back through it.
		http.Error(w, "kastl egress proxy: connection upgrades are not supported with credentials", upgradeStatus)
		return
	}
	if len(requestMasks) > 0 {
		req = req.WithContext(context.WithValue(req.Context(), requestMasksKey{}, requestMasks))
	}
	reverse.ServeHTTP(w, req)
}

// rewrite sends a request to its host over TLS. Accept-Encoding is removed so answers come
// uncompressed and secrets in them can be masked.
func (m *mitmServer) rewrite(out *httputil.ProxyRequest) {
	host := normalizeHost(out.In.TLS.ServerName)
	out.Out.URL.Scheme = "https"
	out.Out.URL.Host = host
	out.Out.Host = host
	out.Out.Header.Del("Accept-Encoding")
	// Keep the guest's X-Forwarded-For absent: the proxy is transparent.
	out.Out.Header.Del("X-Forwarded-For")
}

// responseMasks returns what to hide in the answer to req: the current secrets of its
// host's credentials (logins: their tokens) and the masks of the request itself (the
// secret and tokens it carried, also as Basic values).
func (m *mitmServer) responseMasks(req *http.Request) []mask {
	var masks []mask
	for _, state := range m.proxy.credentials[normalizeHost(req.Host)] {
		login, ok := m.proxy.logins[state.Name]
		if ok {
			masks = append(masks, login.masks()...)
			continue
		}
		secret, _ := state.current()
		if secret != "" {
			masks = append(masks, mask{secret: secret, placeholder: state.Placeholder})
		}
	}
	extra, _ := req.Context().Value(requestMasksKey{}).([]mask)
	return append(masks, extra...)
}

// modifyResponse hides the secrets of the request's host in the answer (headers, body,
// trailers) and asks for a fresh secret after a 401.
func (m *mitmServer) modifyResponse(resp *http.Response) error {
	host := normalizeHost(resp.Request.Host)
	for _, state := range m.proxy.credentials[host] {
		if resp.StatusCode != http.StatusUnauthorized {
			break
		}
		if state.registry != nil {
			state.registry.learnRealm(resp.Header, state.Hosts)
		}
		secret, _ := state.current()
		if containsSecret(resp.Request.Header, state.headers(), secret) {
			m.proxy.requestRefresh(state.Name)
		}
	}
	masks := m.responseMasks(resp.Request)
	maskHeaders(resp.Header, masks)
	realm, isRealm := resp.Request.Context().Value(realmKey{}).(realmAnswer)
	if (len(masks) == 0 && !isRealm) || resp.StatusCode == http.StatusSwitchingProtocols {
		// Nothing to hide; upgrades carrying a secret were refused in handle.
		return nil
	}
	if resp.Request.Method == http.MethodHead || resp.StatusCode == http.StatusNoContent ||
		resp.StatusCode == http.StatusNotModified {
		// No body to mask: Content-Length stays, it is what a HEAD request asks for (registry
		// clients check blobs with it).
		return nil
	}
	switch encoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))); encoding {
	case "", "identity":
	case "gzip", "x-gzip":
		// Sent although the request asked for no encoding: decode to mask.
		body, err := gzip.NewReader(resp.Body)
		if err != nil {
			return fmt.Errorf("decode gzip answer to check it for secrets: %w", err)
		}
		resp.Body = struct {
			io.Reader
			io.Closer
		}{body, resp.Body}
		resp.Header.Del("Content-Encoding")
	default:
		return fmt.Errorf("answer in content encoding %q cannot be checked for secrets", encoding)
	}
	for _, state := range m.proxy.credentials[host] {
		login, ok := m.proxy.logins[state.Name]
		if ok {
			err := login.answered(resp)
			if err != nil {
				return err
			}
		}
	}
	// A request only shaped like a token request (realmLikely) may be something else, e.g.
	// git's info/refs: its answer is swapped only if it is JSON.
	if isRealm && resp.StatusCode == http.StatusOK && (realm.match == realmKnown || isJSON(resp.Header)) {
		err := swapRealmAnswer(resp, realm.registry, time.Now())
		if err != nil {
			return err
		}
	}
	resp.Body = &trailerMasker{ReadCloser: newMaskingReader(resp.Body, masks), resp: resp, masks: masks}
	resp.ContentLength = -1
	resp.Header.Del("Content-Length")
	return nil
}

// trailerMasker masks the trailers of resp when its body is closed: the transport fills
// resp.Trailer at the end of the body, and httputil.ReverseProxy closes the body before it
// copies the trailers to the guest.
type trailerMasker struct {
	io.ReadCloser
	resp  *http.Response
	masks []mask
}

// Close closes the body, then masks the trailers it brought.
func (t *trailerMasker) Close() error {
	err := t.ReadCloser.Close()
	maskHeaders(t.resp.Trailer, t.masks)
	return err
}

// maskingTransport masks the headers of 1xx answers (103 Early Hints …), which
// httputil.ReverseProxy forwards to the guest before the final answer and modifyResponse.
type maskingTransport struct {
	base http.RoundTripper
	mitm *mitmServer
}

// RoundTrip adds a trace that masks 1xx headers in place. It is composed before the trace of
// ReverseProxy (added earlier, called after ours), which copies them to the guest.
func (t *maskingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	masks := t.mitm.responseMasks(req)
	trace := &httptrace.ClientTrace{
		Got1xxResponse: func(_ int, header textproto.MIMEHeader) error {
			maskHeaders(http.Header(header), masks)
			return nil
		},
	}
	return t.base.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
}

// containsSecret reports whether a forwarded request carried secret.
func containsSecret(header http.Header, names []string, secret string) bool {
	return secret != "" && containsPlaceholder(header, names, secret)
}

// secret returns the current secret of state (logins: the stored access token).
func (p *Proxy) secret(state *credentialState) (string, error) {
	login, ok := p.logins[state.Name]
	if ok {
		return login.secret()
	}
	secret, errText := state.current()
	if secret != "" {
		return secret, nil
	}
	if errText != "" {
		return "", errors.New(errText)
	}
	return "", errors.New("waiting for the secret from the host")
}

// hostError answers a request that failed on the host side of credential: the detail goes to
// the log only, since it may name host paths.
func hostError(w http.ResponseWriter, log *GuestLog, status int, credential string, err error) {
	log.Logf("credential %s: %v", credential, err)
	http.Error(w, fmt.Sprintf("kastl egress proxy: credential %s failed on the host.\n"+
		"See the kastl daemon log on the host.\n", credential), status)
}

// chanListener is a net.Listener of connections pushed to it.
type chanListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newChanListener() *chanListener {
	return &chanListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

// push hands conn to Accept (or closes it if the listener is closed).
func (l *chanListener) push(conn net.Conn) {
	select {
	case l.conns <- conn:
	case <-l.closed:
		_ = conn.Close() // Nobody serves it.
	}
}

// Accept returns the next pushed connection, or net.ErrClosed once closed.
func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

// Close ends Accept.
func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

// Addr returns a name for logs: the listener has no address.
func (l *chanListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "egress-mitm", Net: "unix"}
}

// requestMasksKey is the context key of the masks of one request (encoded Basic values).
type requestMasksKey struct{}

// realmKey is the context key of the registry whose token endpoint a request asks
// (realmAnswer): its answer is swapped.
type realmKey struct{}
