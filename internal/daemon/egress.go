package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/desertbit/closer/v4"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/egress"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/vsock"
)

const (
	// hostPortDialTimeout bounds connecting to a host port for the guest.
	hostPortDialTimeout = 5 * time.Second
	// controlRetry is the wait between attempts to reach the egress proxy's control socket.
	controlRetry = time.Second
	// acceptRetry is the pause after a failed accept (e.g. out of file descriptors).
	acceptRetry = 100 * time.Millisecond
	// minAskedRefresh is how often the proxy can make the daemon fetch a credential again.
	minAskedRefresh = time.Minute
	// retryFailedFetch is the wait before a failed fetch of a credential is repeated, doubled
	// after each further failure up to maxFailedFetchWait or the credential's refresh
	// interval, whichever is shorter.
	retryFailedFetch = time.Minute
	// maxFailedFetchWait bounds the wait between failed fetches.
	maxFailedFetchWait = time.Hour
)

// CredentialSource is where the daemon gets the secret of a credential (from the local
// override, never the repository config): a file or a command on the host.
type CredentialSource struct {
	Name    string        `json:"name"`
	File    string        `json:"file,omitempty"`
	Command []string      `json:"command,omitempty"`
	Refresh time.Duration `json:"refresh"`
}

// CredentialSourceFromConfig converts a resolved credential of the override. Login
// credentials (Claude) have no source: their tokens come from logins in the VM.
func CredentialSourceFromConfig(c config.Credential) (CredentialSource, bool) {
	if c.Login() {
		return CredentialSource{}, false
	}
	return CredentialSource{Name: c.Name, File: c.File, Command: c.Command, Refresh: c.RefreshInterval()}, true
}

// egressCommand returns the argv of the egress proxy for spec, the socket to wait for and
// its name for messages.
func egressCommand(spec egress.Spec) ([]string, string, string, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, "", "", fmt.Errorf("locate kastl executable: %w", err)
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return nil, "", "", fmt.Errorf("encode egress proxy spec: %w", err)
	}
	return []string{self, egress.Arg, string(data)}, spec.ConnectSocket, "egress proxy", nil
}

// hostPortsSocket returns the Unix socket on which cloud-hypervisor hands over the guest's
// connections to host ports (empty without host ports).
func hostPortsSocket(spec Spec) string {
	if len(spec.HostPorts) == 0 || spec.VM.VsockSocket == "" {
		return ""
	}
	return spec.VM.VsockSocket + "_" + strconv.Itoa(seed.HostPortsPort)
}

// listenHostPorts serves the guest's connections to host ports: the agent sends
// "PORT <n>\n", the daemon connects to 127.0.0.1:<n> (else [::1]:<n>) if n is one of
// Spec.HostPorts and not a port of kastl itself.
func (d *Daemon) listenHostPorts(h closer.H) error {
	path := hostPortsSocket(d.spec)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("listen for host ports: %w", err)
	}
	err = os.Chmod(path, 0o600)
	if err != nil {
		_ = ln.Close() // The chmod error is the one to report.
		return fmt.Errorf("restrict host ports socket: %w", err)
	}
	h.OnClosing(func() {
		_ = ln.Close()      // Unblocks the accept loop.
		_ = os.Remove(path) // Best effort: the runtime directory goes with the VM anyway.
	})
	// Refused and failed connections are guest-triggered: their log lines are limited.
	guestLog := egress.NewGuestLog(func(format string, args ...any) {
		d.logger.Warn("host ports: " + fmt.Sprintf(format, args...))
	})
	// The routine runs on the daemon's closer, whose Routine closes it when the function
	// returns: it returns only when the listener is closed. Other accept errors (out of file
	// descriptors after a burst of guest connections) are retried after a pause.
	closer.Routine(d.Closer, func() error {
		for {
			conn, err := ln.Accept()
			if err != nil {
				if d.IsClosing() || errors.Is(err, net.ErrClosed) {
					return nil
				}
				guestLog.Logf("accept connection: %v", err)
				select {
				case <-d.ClosingChan():
					return nil
				case <-time.After(acceptRetry):
				}
				continue
			}
			d.serveHostPort(conn, guestLog)
		}
	})
	d.logger.Info("host ports", "ports", d.spec.HostPorts)
	return nil
}

// serveHostPort connects one guest connection to its host port, in a routine bound to a
// child closer, so closing the daemon closes open connections and waits for the routine.
func (d *Daemon) serveHostPort(conn net.Conn, guestLog *egress.GuestLog) {
	cl := closer.OneWay(d.Closer)
	closer.Hook(cl, func(h closer.H) {
		h.OnClosing(func() {
			_ = conn.Close() // Unblocks the header read, dial or pipe; may already be closed.
		})
	})
	closer.Routine(cl, func() error {
		host := d.dialHostPort(conn, guestLog)
		if host == nil {
			_ = conn.Close() // Refused or not reachable: the guest sees a closed connection.
			return nil       // A failed connection must not close the daemon.
		}
		closer.Hook(cl, func(h closer.H) {
			h.OnClosing(func() {
				_ = host.Close() // Unblocks the pipe; may already be closed.
			})
		})
		vsock.Pipe(conn, host)
		return nil
	})
}

// dialHostPort reads the port the guest asks for and connects to it, or returns nil.
func (d *Daemon) dialHostPort(conn net.Conn, guestLog *egress.GuestLog) net.Conn {
	port, err := readHostPortHeader(conn)
	if err != nil {
		guestLog.Logf("connection: %v", err)
		return nil
	}
	err = d.hostPortAllowed(port)
	if err != nil {
		guestLog.Logf("%v", err)
		return nil
	}
	var host net.Conn
	for _, address := range []string{"127.0.0.1", "::1"} {
		host, err = net.DialTimeout("tcp", net.JoinHostPort(address, strconv.Itoa(port)), hostPortDialTimeout)
		if err == nil {
			return host
		}
	}
	guestLog.Logf("port %d not reachable: %v", port, err)
	return nil
}

// hostPortAllowed checks whether the guest may connect to port on the host; the error says
// why not.
func (d *Daemon) hostPortAllowed(port int) error {
	if !slices.Contains(d.spec.HostPorts, port) {
		return fmt.Errorf("guest asked for port %d, which is not in network.hostPorts", port)
	}
	// Never the forwards of kastl itself (SSH into this VM and its forwarded ports) …
	if slices.ContainsFunc(d.spec.Forwards, func(fwd Forward) bool { return fwd.HostPort == port }) {
		return fmt.Errorf("port %d is forwarded into this VM by kastl", port)
	}
	// … nor those of other VMs (checked per connection: they start and stop meanwhile).
	if d.spec.StateRoots.Data == "" {
		return nil
	}
	others, err := d.spec.StateRoots.OtherVMPorts(d.spec.Name, Running)
	if err != nil {
		return fmt.Errorf("port %d: find the ports of other VMs: %w", port, err)
	}
	if others[port] {
		return fmt.Errorf("port %d belongs to another kastl VM (SSH or forwarded port)", port)
	}
	return nil
}

// readHostPortHeader reads the "PORT <n>\n" line the agent sends.
func readHostPortHeader(conn net.Conn) (int, error) {
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second)) // The agent sends it at once.
	var line []byte
	buf := make([]byte, 1)
	for len(line) < 16 {
		_, err := conn.Read(buf)
		if err != nil {
			return 0, fmt.Errorf("read header: %w", err)
		}
		if buf[0] == '\n' {
			_ = conn.SetReadDeadline(time.Time{}) // Back to blocking reads.
			value, ok := strings.CutPrefix(string(line), "PORT ")
			if !ok {
				return 0, fmt.Errorf("bad header %q", line)
			}
			port, err := strconv.Atoi(value)
			if err != nil || port < 1 || port > 65535 {
				return 0, fmt.Errorf("bad port %q", value)
			}
			return port, nil
		}
		line = append(line, buf[0])
	}
	return 0, errors.New("header too long")
}

// credentialManager fetches the secrets of the credentials on the host (files, commands)
// and hands them to the egress proxy: at the start, every refresh interval, sooner after a
// failure, and when the proxy asks (after a 401, or for a secret it does not have).
//
// How often host commands run is the daemon's decision alone: the proxy parses guest
// traffic. The state below therefore outlives the connections of the proxy; one that
// reconnects gets the secrets fetched last, not new fetches.
type credentialManager struct {
	socket   string
	sources  []CredentialSource
	warnings *warningList
	logger   *slog.Logger
	// fetch gets a secret; a field so tests can replace it.
	fetch func(ctx context.Context, source CredentialSource) (string, error)
	// minAskedRefresh is how often the proxy can make it fetch a credential again; a field so
	// tests can shorten it.
	minAskedRefresh time.Duration
	// retryFailed is the wait before a failed fetch is repeated; a field so tests can
	// shorten it.
	retryFailed time.Duration

	// Used by run's goroutine only.
	due      map[string]time.Time            // when each credential is fetched next
	fetched  map[string]time.Time            // when each credential was fetched last
	results  map[string]egress.SecretMessage // what the last fetch of each credential gave
	failures map[string]int                  // failed fetches in a row
}

func newCredentialManager(socket string, sources []CredentialSource, warnings *warningList, logger *slog.Logger) *credentialManager {
	return &credentialManager{socket: socket, sources: sources, warnings: warnings, logger: logger, fetch: fetchSource,
		minAskedRefresh: minAskedRefresh, retryFailed: retryFailedFetch,
		due: map[string]time.Time{}, fetched: map[string]time.Time{}, results: map[string]egress.SecretMessage{},
		failures: map[string]int{}}
}

// fetchSource reads the secret of source.
func fetchSource(ctx context.Context, source CredentialSource) (string, error) {
	return egress.FetchSecret(ctx, config.Credential{Name: source.Name, File: source.File, Command: source.Command})
}

// run serves the proxy until closing is closed; a lost connection is retried.
func (m *credentialManager) run(closing <-chan struct{}) error {
	for {
		client, err := m.connect(closing)
		if err != nil {
			return nil // Closing.
		}
		m.serve(closing, client)
		_ = client.Close() // Reconnect or end.
		select {
		case <-closing:
			return nil
		case <-time.After(controlRetry):
		}
	}
}

// connect connects to the control socket, retrying until closing.
func (m *credentialManager) connect(closing <-chan struct{}) (*egress.ControlClient, error) {
	for {
		client, err := egress.DialControl(m.socket)
		if err == nil {
			return client, nil
		}
		select {
		case <-closing:
			return nil, errors.New("closing")
		case <-time.After(controlRetry):
		}
	}
}

// serve sends every secret, then refreshes them when due or asked, until the connection
// ends or closing is closed.
func (m *credentialManager) serve(closing <-chan struct{}, client *egress.ControlClient) {
	refreshes := make(chan string)
	ended := make(chan struct{})
	done := make(chan struct{}) // serve returned: nobody reads refreshes any more.
	defer close(done)
	go func() {
		defer close(ended)
		for {
			name, err := client.NextRefresh()
			if err != nil {
				return
			}
			select {
			case refreshes <- name:
			case <-closing:
				return
			case <-done:
				return
			}
		}
	}()

	// A proxy that connects again (restarted, or closing its connection on purpose) gets
	// what the last fetches gave; nothing is fetched before it is due.
	for _, source := range m.sources {
		result, known := m.results[source.Name]
		if !known {
			continue // Never fetched: due at once.
		}
		err := client.Send(result)
		if err != nil {
			m.logger.Warn("hand credential to the egress proxy", "err", err)
			return
		}
	}
	for {
		next := time.Duration(-1)
		for _, source := range m.sources {
			if time.Until(m.due[source.Name]) <= 0 {
				err := m.update(closing, client, source)
				if err != nil {
					m.logger.Warn("hand credential to the egress proxy", "err", err)
					return
				}
			}
			wait := time.Until(m.due[source.Name])
			if next < 0 || wait < next {
				next = wait
			}
		}
		timer := time.NewTimer(next)
		select {
		case <-closing:
			timer.Stop()
			return
		case <-ended:
			timer.Stop()
			return
		case name := <-refreshes:
			timer.Stop()
			// The proxy asks after a 401 and limits itself, but it parses guest traffic: the
			// daemon decides on its own how often host commands run (at most once per
			// minAskedRefresh per credential, only for its credentials).
			last, known := m.fetched[name]
			if !known {
				continue
			}
			earliest := last.Add(m.minAskedRefresh)
			if m.due[name].After(earliest) {
				m.logger.Info("egress proxy asks for a fresh credential", "name", name)
				m.due[name] = earliest
			}
		case <-timer.C:
		}
	}
}

// update fetches the secret of source, sends it (or the error) to the proxy and sets when
// it is fetched next: after the refresh interval, or sooner after a failure (the user logs
// in on the host, unlocks the password manager), waiting twice as long after each further
// one.
func (m *credentialManager) update(closing <-chan struct{}, client *egress.ControlClient, source CredentialSource) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-closing:
			cancel()
		case <-ctx.Done():
		}
	}()
	secret, err := m.fetch(ctx, source)
	msg := egress.SecretMessage{Name: source.Name, Secret: secret}
	key := "credential:" + source.Name
	wait := source.Refresh
	if err != nil {
		msg.Error = err.Error()
		m.logger.Warn("credential", "name", source.Name, "err", err)
		m.warnings.set(key, fmt.Sprintf("credential %s: %v", source.Name, err))
		wait = min(wait, failedFetchWait(m.retryFailed, m.failures[source.Name]))
		m.failures[source.Name]++
	} else {
		m.warnings.set(key, "")
		delete(m.failures, source.Name)
	}
	now := time.Now()
	m.fetched[source.Name] = now
	m.due[source.Name] = now.Add(wait)
	m.results[source.Name] = msg
	return client.Send(msg)
}

// failedFetchWait returns how long to wait after a failed fetch that followed failures
// failed ones: first, doubled each time (the caller caps it at the refresh interval).
func failedFetchWait(first time.Duration, failures int) time.Duration {
	wait := first
	for range failures {
		if wait > maxFailedFetchWait/2 {
			return maxFailedFetchWait
		}
		wait *= 2
	}
	return wait
}
