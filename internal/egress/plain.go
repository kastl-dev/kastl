package egress

import (
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"time"
)

// plainServer serves plain HTTP (port 80) of the guest when a host list applies: every
// request on a connection is checked against the list, not only the first (a keep-alive
// connection to an allowed host must not carry requests for other hosts, which a shared
// front end such as a CDN would route), and forwarded to its host on port 80, resolved by
// the proxy.
type plainServer struct {
	proxy  *Proxy
	server *http.Server
	ln     *chanListener
}

// newPlainServer starts the HTTP server of p's plain HTTP connections.
func newPlainServer(p *Proxy) *plainServer {
	s := &plainServer{proxy: p, ln: newChanListener()}
	reverse := &httputil.ReverseProxy{
		Rewrite:       s.rewrite,
		Transport:     p.transport,
		FlushInterval: -1, // Stream as the server sends.
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			p.guestLog.Logf("forward http://%s%s: %v", req.Host, req.URL.Path, err)
			http.Error(w, "kastl egress proxy: "+err.Error(), http.StatusBadGateway)
		},
		ErrorLog: log.New(p.guestLog, "", 0),
	}
	s.server = &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { s.handle(w, req, reverse) }),
		ReadHeaderTimeout: time.Minute,
		IdleTimeout:       5 * time.Minute,
		ErrorLog:          log.New(p.guestLog, "", 0),
	}
	go func() {
		_ = s.server.Serve(s.ln) // Ends with the process.
	}()
	return s
}

// serve hands a guest connection to the server.
func (s *plainServer) serve(guest net.Conn) {
	s.ln.push(guest)
}

// handle checks the request's host against the lists and forwards it.
func (s *plainServer) handle(w http.ResponseWriter, req *http.Request, reverse *httputil.ReverseProxy) {
	if req.Method == http.MethodConnect {
		refuse(w, http.StatusMethodNotAllowed, "kastl egress proxy: CONNECT is not supported.\n")
		return
	}
	host := requestHost(req)
	if host == "" {
		refuse(w, http.StatusForbidden, "kastl egress proxy: request without Host header.\n")
		return
	}
	if !s.proxy.policy.Allowed(host) {
		s.proxy.status.blockedHost(host)
		s.proxy.guestLog.Logf("refused %s", host)
		refuse(w, http.StatusForbidden, fmt.Sprintf("kastl: %s is not allowed by network.internet of this VM.\n"+
			"Add it to network.internet in .kastl/config.yaml or the local override and run kastl restart.\n", host))
		return
	}
	reverse.ServeHTTP(w, req)
}

// rewrite sends a request to its host on port 80 (the port the guest connected to).
func (s *plainServer) rewrite(out *httputil.ProxyRequest) {
	out.Out.URL.Scheme = "http"
	out.Out.URL.Host = net.JoinHostPort(requestHost(out.In), "80")
	out.Out.Host = out.In.Host
	// Keep the guest's X-Forwarded-For absent: the proxy is transparent.
	out.Out.Header.Del("X-Forwarded-For")
}

// requestHost returns the normalized host name of req without port, or "".
func requestHost(req *http.Request) string {
	host := req.Host
	hostOnly, _, err := net.SplitHostPort(host)
	if err == nil {
		host = hostOnly
	}
	return normalizeHost(strings.Trim(host, "[]"))
}

// refuse answers a request with status and message and ends the connection.
func refuse(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, message) // The guest may have gone.
}
