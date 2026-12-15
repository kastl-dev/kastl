package egress

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"
)

// The control socket connects the daemon to the proxy: the daemon sends the secrets of
// the credentials (it runs the host commands, the proxy must not), the proxy asks for a
// fresh secret after a 401. Messages are JSON lines; one connection at a time.

// SecretMessage carries a secret (or the error fetching it) from the daemon to the proxy.
type SecretMessage struct {
	Name   string `json:"name"`
	Secret string `json:"secret,omitempty"`
	Error  string `json:"error,omitempty"`
}

// RefreshMessage asks the daemon to fetch a secret again.
type RefreshMessage struct {
	Refresh string `json:"refresh"`
}

// maxControlLine bounds a control message.
const maxControlLine = 1 << 20

// ServeControl serves the daemon's connections from ln until ln is closed; other accept
// errors are retried (see serveListener).
func (p *Proxy) ServeControl(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			p.guestLog.Logf("control socket: %v", err)
			time.Sleep(acceptRetry)
			continue
		}
		p.handleControl(conn) // One at a time: the daemon keeps one connection.
	}
}

// handleControl reads secrets from conn and sends refresh requests to it until it ends.
func (p *Proxy) handleControl(conn net.Conn) {
	defer func() {
		_ = conn.Close() // The daemon reconnects.
	}()
	var writeMu sync.Mutex
	encoder := json.NewEncoder(conn)
	p.setRefresh(func(name string) {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second)) // Do not block requests.
		err := encoder.Encode(RefreshMessage{Refresh: name})
		if err != nil {
			logf("ask for credential %s: %v", name, err)
		}
	})
	defer p.setRefresh(nil)

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), maxControlLine)
	for scanner.Scan() {
		var msg SecretMessage
		err := json.Unmarshal(scanner.Bytes(), &msg)
		if err != nil {
			logf("control message: %v", err)
			return
		}
		err = p.setSecret(msg.Name, msg.Secret, msg.Error)
		if err != nil {
			logf("control message: %v", err)
		}
	}
	// Nil when the daemon closed the connection; else a read error or a line that is too long.
	err := scanner.Err()
	if err != nil {
		logf("control connection: %v", err)
	}
}

// ControlClient is the daemon's connection to the proxy's control socket.
type ControlClient struct {
	conn    net.Conn
	writeMu sync.Mutex
	encoder *json.Encoder
	scanner *bufio.Scanner
}

// DialControl connects to the control socket at path.
func DialControl(path string) (*ControlClient, error) {
	conn, err := net.Dial("unix", path)
	if err != nil {
		return nil, fmt.Errorf("connect to egress proxy: %w", err)
	}
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), maxControlLine)
	return &ControlClient{conn: conn, encoder: json.NewEncoder(conn), scanner: scanner}, nil
}

// Send hands a secret (or the error fetching it) to the proxy.
func (c *ControlClient) Send(msg SecretMessage) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)) // The proxy reads promptly.
	err := c.encoder.Encode(msg)
	if err != nil {
		return fmt.Errorf("send credential %s to egress proxy: %w", msg.Name, err)
	}
	return nil
}

// NextRefresh waits for the next refresh request of the proxy and returns its credential
// name; it fails once the connection ended.
func (c *ControlClient) NextRefresh() (string, error) {
	for c.scanner.Scan() {
		var msg RefreshMessage
		err := json.Unmarshal(c.scanner.Bytes(), &msg)
		if err != nil {
			return "", fmt.Errorf("decode egress proxy message: %w", err)
		}
		if msg.Refresh != "" {
			return msg.Refresh, nil
		}
	}
	err := c.scanner.Err()
	if err == nil {
		err = errors.New("egress proxy closed the control connection")
	}
	return "", err
}

// Close ends the connection.
func (c *ControlClient) Close() error {
	return c.conn.Close()
}

// listenSocket listens on a Unix socket at path that only the host user may use. The
// sockets of the guest are reached by cloud-hypervisor (same user).
func listenSocket(path string) (net.Listener, error) {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale socket %s: %w", path, err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	err = os.Chmod(path, 0o600)
	if err != nil {
		_ = ln.Close() // The chmod error is the one to report.
		return nil, fmt.Errorf("restrict %s: %w", path, err)
	}
	return ln, nil
}
