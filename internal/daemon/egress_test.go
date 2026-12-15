package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/desertbit/closer/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/egress"
	"github.com/kastl-dev/kastl/internal/state"
)

func TestReadHostPortHeader(t *testing.T) {
	tests := []struct {
		input   string
		want    int
		wantErr string
	}{
		{"PORT 8080\n", 8080, ""},
		{"PORT 0\n", 0, "bad port"},
		{"PORT 70000\n", 0, "bad port"},
		{"PORT x\n", 0, "bad port"},
		{"CONNECT 1\n", 0, "bad header"},
		{"PORT 1234567890123\n", 0, "too long"},
		{"PORT 1", 0, "read header"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			a, b := net.Pipe()
			go func() {
				_, _ = b.Write([]byte(tt.input))
				_ = b.Close()
			}()
			port, err := readHostPortHeader(a)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, port)
		})
	}
}

func TestServeHostPort(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	go func() {
		for {
			conn, err := backend.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("hello from the host\n"))
			_ = conn.Close()
		}
	}()
	held, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Close() })
	go func() {
		for {
			conn, err := held.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("open\n")) // And stays open.
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
	port := backend.Addr().(*net.TCPAddr).Port
	heldPort := held.Addr().(*net.TCPAddr).Port
	cl := closer.New()
	t.Cleanup(func() { _ = cl.Close() })
	d := &Daemon{
		Closer: cl,
		spec: Spec{
			HostPorts: []int{port, heldPort, 2222},
			Forwards:  []Forward{{HostPort: 2222, GuestPort: 22}},
		},
		logger: slog.New(slog.DiscardHandler),
	}

	open := func(t *testing.T, header string) net.Conn {
		t.Helper()
		guest, daemonSide := net.Pipe()
		d.serveHostPort(daemonSide, egress.NewGuestLog(t.Logf))
		_ = guest.SetDeadline(time.Now().Add(5 * time.Second))
		_, err := guest.Write([]byte(header))
		require.NoError(t, err)
		return guest
	}
	request := func(t *testing.T, header string) string {
		t.Helper()
		data, _ := io.ReadAll(open(t, header)) // Ends with EOF or a closed pipe.
		return string(data)
	}

	assert.Equal(t, "hello from the host\n", request(t, "PORT "+strconv.Itoa(port)+"\n"))
	assert.Empty(t, request(t, "PORT 1\n"), "not in network.hostPorts")
	assert.Empty(t, request(t, "PORT 2222\n"), "a forward of kastl itself")
	assert.ErrorContains(t, d.hostPortAllowed(2222), "forwarded into this VM")
	assert.NoError(t, d.hostPortAllowed(port))

	// An open connection ends when the daemon closes, and closing waits for it.
	guest := open(t, "PORT "+strconv.Itoa(heldPort)+"\n")
	line := make([]byte, 5)
	_, err = io.ReadFull(guest, line)
	require.NoError(t, err)
	assert.Equal(t, "open\n", string(line))
	require.NoError(t, cl.Close())
	_, err = guest.Read(line)
	assert.Error(t, err, "the host port connection is closed with the daemon")
}

func TestHostPortOfAnotherVM(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	roots := state.Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	other := roots.Paths("other")
	require.NoError(t, other.Ensure())
	require.NoError(t, os.WriteFile(other.SSHPortFile(), []byte("2201\n"), 0o600))
	require.NoError(t, state.WriteJSON(other.DaemonSpec(), Spec{Forwards: []Forward{{HostPort: 8080, GuestPort: 80}}}))
	d := &Daemon{spec: Spec{Name: "self", HostPorts: []int{2201, 8080, 11434}, StateRoots: roots}}

	assert.ErrorContains(t, d.hostPortAllowed(2201), "another kastl VM", "its SSH port")
	assert.NoError(t, d.hostPortAllowed(8080), "the spec of a stopped VM stays: its forwards are free")
	assert.NoError(t, d.hostPortAllowed(11434))

	pid, exited := startFakeDaemon(t, other.DaemonSpec())
	require.NoError(t, os.WriteFile(other.PIDFile(), []byte(strconv.Itoa(pid)+"\n"), 0o600))
	assert.True(t, Running(other))
	assert.ErrorContains(t, d.hostPortAllowed(2201), "another kastl VM", "its SSH port")
	assert.ErrorContains(t, d.hostPortAllowed(8080), "another kastl VM", "a forward of the running VM")
	assert.NoError(t, d.hostPortAllowed(11434))
	stopped, err := Stop(other.PIDFile(), 5*time.Second)
	require.NoError(t, err)
	require.True(t, stopped)
	<-exited
	assert.False(t, Running(other))
	assert.NoError(t, d.hostPortAllowed(8080), "free again once the VM stopped")

	broken := &Daemon{spec: Spec{Name: "self", HostPorts: []int{11434},
		StateRoots: state.Roots{Data: filepath.Join(t.TempDir(), "file")}}}
	require.NoError(t, os.WriteFile(broken.spec.StateRoots.Data, nil, 0o600))
	assert.ErrorContains(t, broken.hostPortAllowed(11434), "other VMs", "refused when other VMs cannot be checked")
}

func TestHostPortsSocket(t *testing.T) {
	spec := Spec{HostPorts: []int{1}}
	spec.VM.VsockSocket = "/run/v.sock"
	assert.Equal(t, "/run/v.sock_1002", hostPortsSocket(spec))
	assert.Empty(t, hostPortsSocket(Spec{}))
}

func TestCredentialSourceFromConfig(t *testing.T) {
	source, ok := CredentialSourceFromConfig(config.Credential{Name: "gh", Command: []string{"gh", "auth", "token"}})
	require.True(t, ok)
	assert.Equal(t, "gh", source.Name)
	assert.Equal(t, []string{"gh", "auth", "token"}, source.Command)
	assert.Equal(t, config.DefaultCommandRefresh, source.Refresh)

	_, ok = CredentialSourceFromConfig(config.Credential{Name: "claude", Service: config.ServiceClaude})
	assert.False(t, ok, "logins have no host source")
}

func TestCredentialManager(t *testing.T) {
	dir, err := os.MkdirTemp("", "cred") // Short: Unix socket paths are limited.
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "control")

	warnings := &warningList{}
	var mu sync.Mutex
	fetches := map[string]int{}
	manager := newCredentialManager(socket, []CredentialSource{
		{Name: "good", Refresh: time.Hour},
		{Name: "bad", Refresh: time.Hour},
	}, warnings, slog.New(slog.DiscardHandler))
	manager.minAskedRefresh = 300 * time.Millisecond
	manager.fetch = func(_ context.Context, source CredentialSource) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		fetches[source.Name]++
		if source.Name == "bad" {
			return "", errors.New("gh: not logged in")
		}
		return "secret-" + strconv.Itoa(fetches[source.Name]), nil
	}

	closing := make(chan struct{})
	done := make(chan struct{})
	go func() {
		_ = manager.run(closing)
		close(done)
	}()
	// The proxy starts later than the manager: it retries.
	time.Sleep(50 * time.Millisecond)
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	conn, err := ln.Accept()
	require.NoError(t, err)
	scanner := bufio.NewScanner(conn)
	next := func() egress.SecretMessage {
		t.Helper()
		require.True(t, scanner.Scan())
		var msg egress.SecretMessage
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &msg))
		return msg
	}

	got := map[string]egress.SecretMessage{}
	for range 2 {
		msg := next()
		got[msg.Name] = msg
	}
	assert.Equal(t, "secret-1", got["good"].Secret)
	assert.Equal(t, "gh: not logged in", got["bad"].Error)
	assert.Contains(t, strings.Join(warnings.list(), "\n"), "credential bad: gh: not logged in")

	// The proxy asks for a fresh secret after a 401: fetched again, but not more often than
	// minAskedRefresh however often it asks, and only for the daemon's own credentials.
	asked := time.Now()
	encoder := json.NewEncoder(conn)
	for range 20 {
		require.NoError(t, encoder.Encode(egress.RefreshMessage{Refresh: "good"}))
		require.NoError(t, encoder.Encode(egress.RefreshMessage{Refresh: "unknown"}))
	}
	msg := next()
	assert.Equal(t, "good", msg.Name)
	assert.Equal(t, "secret-2", msg.Secret)
	assert.GreaterOrEqual(t, time.Since(asked), manager.minAskedRefresh/2, "postponed to minAskedRefresh after the last fetch")
	time.Sleep(2 * manager.minAskedRefresh)
	mu.Lock()
	assert.Equal(t, map[string]int{"good": 2, "bad": 1}, fetches, "one fetch for all requests, none for unknown names")
	mu.Unlock()

	close(closing)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("manager did not end")
	}
	_ = conn.Close()
}

// The proxy parses guest traffic: closing its control connection must not make the daemon
// run host commands again. A failed fetch is repeated sooner than the refresh interval.
func TestCredentialManagerReconnectAndRetry(t *testing.T) {
	dir, err := os.MkdirTemp("", "cred") // Short: Unix socket paths are limited.
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "control")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	fetches := map[string]int{}
	manager := newCredentialManager(socket, []CredentialSource{
		{Name: "good", Refresh: time.Hour},
		{Name: "late", Refresh: time.Hour},
	}, &warningList{}, slog.New(slog.DiscardHandler))
	manager.retryFailed = 2 * time.Second // Longer than the reconnect below takes (controlRetry).
	manager.fetch = func(_ context.Context, source CredentialSource) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		fetches[source.Name]++
		if source.Name == "late" && fetches[source.Name] == 1 {
			return "", errors.New("gh: not logged in")
		}
		return source.Name + "-" + strconv.Itoa(fetches[source.Name]), nil
	}
	closing := make(chan struct{})
	done := make(chan struct{})
	go func() {
		_ = manager.run(closing)
		close(done)
	}()
	t.Cleanup(func() {
		close(closing)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("manager did not end")
		}
	})

	// accept takes the next connection of the manager and returns its first two messages.
	accept := func() (net.Conn, *bufio.Scanner, map[string]egress.SecretMessage) {
		t.Helper()
		conn, err := ln.Accept()
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		scanner := bufio.NewScanner(conn)
		got := map[string]egress.SecretMessage{}
		for range 2 {
			require.True(t, scanner.Scan())
			var msg egress.SecretMessage
			require.NoError(t, json.Unmarshal(scanner.Bytes(), &msg))
			got[msg.Name] = msg
		}
		return conn, scanner, got
	}

	started := time.Now()
	conn, _, got := accept()
	assert.Equal(t, "good-1", got["good"].Secret)
	assert.Equal(t, "gh: not logged in", got["late"].Error)

	// The proxy drops its connection: the manager sends what it has, without fetching.
	require.NoError(t, conn.Close())
	_, scanner, got := accept()
	assert.Equal(t, "good-1", got["good"].Secret)
	assert.Equal(t, "gh: not logged in", got["late"].Error)
	mu.Lock()
	assert.Equal(t, map[string]int{"good": 1, "late": 1}, fetches, "reconnects fetch nothing")
	mu.Unlock()
	require.Less(t, time.Since(started), manager.retryFailed, "the test was too slow to tell")

	// The failed credential is fetched again after retryFailed, long before its refresh.
	require.True(t, scanner.Scan())
	var msg egress.SecretMessage
	require.NoError(t, json.Unmarshal(scanner.Bytes(), &msg))
	assert.Equal(t, egress.SecretMessage{Name: "late", Secret: "late-2"}, msg)
	assert.GreaterOrEqual(t, time.Since(started), manager.retryFailed)
	mu.Lock()
	assert.Equal(t, map[string]int{"good": 1, "late": 2}, fetches)
	mu.Unlock()
}

func TestFailedFetchWait(t *testing.T) {
	assert.Equal(t, time.Minute, failedFetchWait(time.Minute, 0))
	assert.Equal(t, 2*time.Minute, failedFetchWait(time.Minute, 1))
	assert.Equal(t, 32*time.Minute, failedFetchWait(time.Minute, 5))
	assert.Equal(t, maxFailedFetchWait, failedFetchWait(time.Minute, 6))
	assert.Equal(t, maxFailedFetchWait, failedFetchWait(time.Minute, 1000), "no overflow")
}
