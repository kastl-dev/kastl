package egress

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
)

// Run is the proxy process (kastl __egress-proxy <spec>): it serves the guest's
// connections and DNS queries and the daemon's control connection until it is terminated.
// The sandbox starts it in its network namespace, after installing the filter.
func Run(specJSON string) error {
	var spec Spec
	err := json.Unmarshal([]byte(specJSON), &spec)
	if err != nil {
		return fmt.Errorf("decode egress proxy spec: %w", err)
	}
	proxy, err := NewProxy(spec)
	if err != nil {
		return err
	}
	stop, err := proxy.Listen()
	if err != nil {
		return err
	}
	defer stop()
	logf("serving (%s)", proxy.describe())

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	<-signals
	return nil
}

// Listen listens on the sockets of the spec and serves them; the returned function stops
// that and removes the sockets.
func (p *Proxy) Listen() (func(), error) {
	if p.spec.ConnectSocket == "" || p.spec.DNSSocket == "" || p.spec.DNSServer == "" {
		return nil, errors.New("egress proxy spec: sockets or DNS server missing")
	}
	var listeners []net.Listener
	var paths []string
	stop := func() {
		for _, ln := range listeners {
			_ = ln.Close() // Ends the serve loops.
		}
		for _, path := range paths {
			_ = os.Remove(path) // Best effort; the daemon removes stale sockets.
		}
		if p.mitm != nil {
			_ = p.mitm.ln.Close() // Ends the HTTP server.
		}
	}
	listen := func(path string, serve func(net.Listener)) error {
		ln, err := listenSocket(path)
		if err != nil {
			return err
		}
		listeners = append(listeners, ln)
		paths = append(paths, path)
		go serve(ln)
		return nil
	}
	if p.spec.ControlSocket != "" {
		err := listen(p.spec.ControlSocket, p.ServeControl)
		if err != nil {
			stop()
			return nil, err
		}
	}
	err := listen(p.spec.DNSSocket, p.ServeDNS)
	if err != nil {
		stop()
		return nil, err
	}
	// Last: the daemon waits for this socket before it starts the VM.
	err = listen(p.spec.ConnectSocket, p.ServeConnect)
	if err != nil {
		stop()
		return nil, err
	}
	err = p.status.write()
	if err != nil {
		logf("write status: %v", err)
	}
	return stop, nil
}

// describe summarizes the configuration for the log.
func (p *Proxy) describe() string {
	mode := "all hosts"
	if !p.policy.Open() {
		mode = fmt.Sprintf("%d host lists", len(p.policy.Lists))
	}
	return fmt.Sprintf("%s, %d credentials", mode, len(p.spec.Credentials))
}
