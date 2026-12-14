package netfilter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/vmnet"
)

// controlTimeout bounds one update over the control socket.
const controlTimeout = 10 * time.Second

// Update is a request of the daemon to the sandbox over its control socket: the new
// HostRoutePrefixes to block instead of the previous ones.
type Update struct {
	Block []netip.Prefix `json:"block"`
}

// updateReply answers an Update; Error is empty on success.
type updateReply struct {
	Error string `json:"error,omitempty"`
}

// Run is the sandbox: started by the daemon in new user and network namespaces, it waits
// until pasta configured the namespace (vmnet.SandboxReadyFD), installs the filter of the
// vmnet.SandboxSpec specJSON there with its routes, runs spec.Argv (passt) as its child and
// serves spec.ControlSocket, through which the daemon replaces the blocked host routes when
// the routes of the host change. It returns the exit code of passt once passt ended, or an
// error if it could not start it. passt ends with the sandbox (parent death signal SIGKILL);
// the daemon stops pasta.
func Run(specJSON string) (int, error) {
	var spec vmnet.SandboxSpec
	err := json.Unmarshal([]byte(specJSON), &spec)
	if err != nil {
		return 0, fmt.Errorf("decode passt sandbox spec: %w", err)
	}
	if len(spec.Argv) == 0 {
		return 0, errors.New("passt sandbox spec: no command")
	}

	// The parent death signals belong to threads: the one of the sandbox to the thread that
	// sets it, the one of passt to the thread that starts it. Keep both on this thread,
	// which stays alive until passt ended.
	runtime.LockOSThread()
	err = unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGKILL), 0, 0, 0)
	if err != nil {
		return 0, fmt.Errorf("set parent death signal: %w", err)
	}

	// Wait for pasta before anything that can fail: pasta joins the namespaces by the PID of
	// the sandbox, which must not end (and its PID be reused) before. The routes via the
	// gateway need the address of the namespace anyway; passt starts only after the filter.
	err = waitReady(os.NewFile(vmnet.SandboxReadyFD, "pasta ready"))
	if err != nil {
		return 0, err
	}
	control := &controller{filter: Filter{Allow: spec.Allow, Block: spec.Block, DNS: spec.DNS, Gateway: spec.Gateway}}
	err = control.filter.Apply()
	if err != nil {
		return 0, err
	}
	for _, routeErr := range control.filter.AddRoutes() {
		logf("%v", routeErr) // Only the fast rejection is missing; the nftables chain still blocks.
	}

	if spec.ControlSocket != "" {
		ln, err := listenControl(spec.ControlSocket)
		if err != nil {
			return 0, err
		}
		defer func() {
			_ = ln.Close()                    // Ends serve.
			_ = os.Remove(spec.ControlSocket) // Best effort; the daemon removes stale sockets.
		}()
		go control.serve(ln)
	}

	// passt runs without capabilities, as an ordinary user (see the daemon's sandboxAttr):
	// ambient capabilities would pass to it. They belong to the thread, which also starts
	// passt (locked above).
	err = unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0)
	if err != nil {
		return 0, fmt.Errorf("drop ambient capabilities: %w", err)
	}
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	err = cmd.Start()
	if err != nil {
		return 0, fmt.Errorf("start %s: %w", spec.Argv[0], err)
	}
	err = cmd.Wait()
	return exitCode(err), nil
}

// waitReady waits for the byte the daemon writes to ready once pasta configured the
// namespace, and closes ready.
func waitReady(ready *os.File) error {
	if ready == nil {
		return errors.New("passt sandbox: no readiness pipe")
	}
	defer func() {
		_ = ready.Close() // Read once; nothing else comes.
	}()
	_, err := io.ReadFull(ready, make([]byte, 1))
	if err != nil {
		return fmt.Errorf("pasta did not configure the network namespace (%w), see the daemon log", err)
	}
	return nil
}

// exitCode returns the exit code of a waited command like a shell: 128+n for signal n.
func exitCode(err error) int {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		if err != nil {
			return 1
		}
		return 0
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return exitErr.ExitCode()
}

// listenControl listens on the control socket at path, readable only by the host user (the
// runtime directory is private too; the guest has no access to the host file system).
func listenControl(path string) (net.Listener, error) {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale control socket: %w", err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on control socket: %w", err)
	}
	err = os.Chmod(path, 0o600)
	if err != nil {
		_ = ln.Close() // The chmod error is the one to report.
		return nil, fmt.Errorf("restrict control socket: %w", err)
	}
	return ln, nil
}

// controller holds the installed filter and replaces its blocked host routes.
type controller struct {
	mu     sync.Mutex
	filter Filter
}

// update replaces the blocked host routes with block: the nftables chain at once, then the
// routes.
func (c *controller) update(block []netip.Prefix) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.filter
	next.Block = slices.Clone(block)
	err := next.Apply()
	if err != nil {
		return err
	}
	for _, routeErr := range next.SyncRoutes(c.filter) {
		logf("%v", routeErr) // The nftables chain blocks anyway.
	}
	c.filter = next
	logf("blocked host routes now %v", block)
	return nil
}

// serve answers updates on ln until it is closed.
func (c *controller) serve(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				logf("control socket: %v", err)
			}
			return
		}
		c.handle(conn) // One at a time: updates must not interleave.
	}
}

// handle answers one update on conn.
func (c *controller) handle(conn net.Conn) {
	defer func() {
		_ = conn.Close() // The reply was written or failed already.
	}()
	_ = conn.SetDeadline(time.Now().Add(controlTimeout)) // A failure only drops the timeout.
	var request Update
	err := json.NewDecoder(conn).Decode(&request)
	if err != nil {
		logf("control socket: decode update: %v", err)
		return
	}
	var reply updateReply
	err = c.update(request.Block)
	if err != nil {
		logf("update failed: %v", err)
		reply.Error = err.Error()
	}
	err = json.NewEncoder(conn).Encode(reply)
	if err != nil {
		logf("control socket: send reply: %v", err)
	}
}

// SendUpdate asks the sandbox listening on socketPath to block block instead of the host
// routes blocked so far, and waits until it did.
func SendUpdate(ctx context.Context, socketPath string, block []netip.Prefix) error {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return fmt.Errorf("connect to passt sandbox: %w", err)
	}
	defer func() {
		_ = conn.Close() // The reply was read or failed already.
	}()
	deadline, _ := ctx.Deadline()  // Always set by WithTimeout.
	_ = conn.SetDeadline(deadline) // A failure only drops the timeout.

	err = json.NewEncoder(conn).Encode(Update{Block: block})
	if err != nil {
		return fmt.Errorf("send update to passt sandbox: %w", err)
	}
	var reply updateReply
	err = json.NewDecoder(conn).Decode(&reply)
	if err != nil {
		return fmt.Errorf("read reply of passt sandbox: %w", err)
	}
	if reply.Error != "" {
		return fmt.Errorf("passt sandbox: %s", reply.Error)
	}
	return nil
}

// logf writes a line to the daemon log (the sandbox's stderr).
func logf(format string, args ...any) {
	_, _ = fmt.Fprintf(os.Stderr, "passt sandbox: "+format+"\n", args...) // Best effort.
}
