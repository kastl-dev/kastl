package daemon

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/desertbit/closer/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/vm"
)

// fakeDaemonEnv makes the test binary sleep like a daemon (see TestMain), so tests can run
// a process with a real daemon command line.
const fakeDaemonEnv = "KASTL_TEST_FAKE_DAEMON"

func TestMain(m *testing.M) {
	if os.Getenv(fakeDaemonEnv) != "" {
		time.Sleep(time.Minute) // SIGTERM from Stop ends the process earlier.
		os.Exit(0)
	}
	if path := os.Getenv(captureEnv); path != "" {
		os.Exit(runCaptureChild(path, os.Getenv(captureModeEnv))) // See TestCaptureOutput.
	}
	os.Exit(m.Run())
}

func TestIsDaemonCmdline(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		runtimeDir string
		want       bool
	}{
		{name: "daemon of this vm", input: "/usr/bin/kastl\x00__daemon\x00/run/kastl/a/daemon.json\x00", runtimeDir: "/run/kastl/a", want: true},
		{name: "unclean runtime dir", input: "/usr/bin/kastl\x00__daemon\x00/run/kastl/a/daemon.json\x00", runtimeDir: "/run/kastl/a/", want: true},
		{name: "daemon of another vm", input: "/usr/bin/kastl\x00__daemon\x00/run/kastl/b/daemon.json\x00", runtimeDir: "/run/kastl/a"},
		{name: "daemon of a vm with prefix name", input: "/usr/bin/kastl\x00__daemon\x00/run/kastl/a-2/daemon.json\x00", runtimeDir: "/run/kastl/a"},
		{name: "spec in subdirectory", input: "/usr/bin/kastl\x00__daemon\x00/run/kastl/a/x/daemon.json\x00", runtimeDir: "/run/kastl/a"},
		{name: "relative spec path", input: "/usr/bin/kastl\x00__daemon\x00daemon.json\x00", runtimeDir: "."},
		{name: "missing spec path", input: "/usr/bin/kastl\x00__daemon\x00", runtimeDir: "/run/kastl/a"},
		{name: "extra args", input: "/usr/bin/kastl\x00__daemon\x00/run/kastl/a/daemon.json\x00x\x00", runtimeDir: "/run/kastl/a"},
		{name: "other kastl command", input: "/usr/bin/kastl\x00up\x00/run/kastl/a/daemon.json\x00", runtimeDir: "/run/kastl/a"},
		{name: "no args", input: "/usr/bin/sleep\x00", runtimeDir: "/run/kastl/a"},
		{name: "empty", input: "", runtimeDir: "/run/kastl/a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isDaemonCmdline([]byte(tt.input), tt.runtimeDir))
		})
	}
}

// startFakeDaemon runs a process with the command line of the daemon reading specPath. It
// returns once /proc shows the command line, which is empty for a moment after the start.
func startFakeDaemon(t *testing.T, specPath string) (pid int, exited <-chan struct{}) {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)

	cmd := exec.Command(executable, Arg, specPath)
	cmd.Env = append(os.Environ(), fakeDaemonEnv+"=1")
	require.NoError(t, cmd.Start())

	chExited := make(chan struct{})
	go func() {
		_ = cmd.Wait() // Reaps the process; the exit status does not matter.
		close(chExited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill() // May already be gone.
		<-chExited
	})
	cmdlinePath := fmt.Sprintf("/proc/%d/cmdline", cmd.Process.Pid)
	require.Eventually(t, func() bool {
		cmdline, err := os.ReadFile(cmdlinePath)
		return err == nil && isDaemonCmdline(cmdline, filepath.Dir(specPath))
	}, 5*time.Second, time.Millisecond, "the command line of the fake daemon")
	return cmd.Process.Pid, chExited
}

func TestRunningPIDOfAnotherVM(t *testing.T) {
	runtime := t.TempDir()
	dirA := filepath.Join(runtime, "a")
	dirB := filepath.Join(runtime, "b")
	require.NoError(t, os.MkdirAll(dirA, 0o700))
	require.NoError(t, os.MkdirAll(dirB, 0o700))

	pid, exited := startFakeDaemon(t, filepath.Join(dirB, "daemon.json"))

	// A stale PID file of VM a whose PID now belongs to the daemon of VM b.
	pidFileA := filepath.Join(dirA, "daemon.pid")
	require.NoError(t, os.WriteFile(pidFileA, []byte(strconv.Itoa(pid)+"\n"), 0o600))
	got, err := RunningPID(pidFileA)
	require.NoError(t, err)
	assert.Zero(t, got, "the daemon of another VM must not count as running")

	stopped, err := Stop(pidFileA, time.Second)
	require.NoError(t, err)
	assert.False(t, stopped)
	select {
	case <-exited:
		t.Fatal("stop signaled the daemon of another VM")
	default:
	}

	// The PID file of VM b finds and stops its daemon.
	pidFileB := filepath.Join(dirB, "daemon.pid")
	require.NoError(t, os.WriteFile(pidFileB, []byte(strconv.Itoa(pid)+"\n"), 0o600))
	got, err = RunningPID(pidFileB)
	require.NoError(t, err)
	assert.Equal(t, pid, got)

	stopped, err = Stop(pidFileB, 5*time.Second)
	require.NoError(t, err)
	assert.True(t, stopped)
}

func TestRunningPID(t *testing.T) {
	dir := t.TempDir()

	tests := []struct {
		name    string
		content *string
		want    int
	}{
		{name: "missing file"},
		{name: "garbage", content: ptr("nope")},
		{name: "not a daemon", content: ptr(strconv.Itoa(os.Getpid()))},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(dir, fmt.Sprintf("pid%d", i))
			if tt.content != nil {
				require.NoError(t, os.WriteFile(path, []byte(*tt.content), 0o600))
			}
			got, err := RunningPID(path)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	stopped, err := Stop(filepath.Join(dir, "missing"), time.Second)
	require.NoError(t, err)
	assert.False(t, stopped)
}

func ptr(s string) *string { return &s }

// echoHybridVsock emulates cloud-hypervisor: it accepts CONNECT for wantPort and echoes data.
func echoHybridVsock(t *testing.T, wantPort uint32) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "v.sock")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				line, err := r.ReadString('\n')
				if err != nil || line != fmt.Sprintf("CONNECT %d\n", wantPort) {
					return
				}
				_, _ = io.WriteString(conn, "OK 1\n")
				_, _ = io.Copy(conn, r)
			}()
		}
	}()
	return path
}

func TestAcceptLoopForwardsToVsock(t *testing.T) {
	sock := echoHybridVsock(t, seed.VsockPort(22))

	cl := closer.New()
	defer cl.Close()

	d := &Daemon{
		Closer: cl,
		spec:   Spec{VM: vm.Spec{VsockSocket: sock}},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closer.Hook(cl, func(h closer.H) {
		h.OnClosing(func() { _ = ln.Close() })
	})
	// Go through the daemon like production code does (closer.Routine needs the embedded closer).
	closer.Routine(d.Closer, func() error {
		return d.acceptLoop(ln, Forward{GuestPort: 22})
	})

	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer conn.Close()

	_, err = io.WriteString(conn, "ping")
	require.NoError(t, err)

	buf := make([]byte, 4)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.ReadFull(conn, buf)
	require.NoError(t, err)
	assert.Equal(t, "ping", string(buf))

	require.NoError(t, cl.Close())
}

// fakeCloudHypervisor puts a cloud-hypervisor stub into PATH that records its
// arguments and sleeps until killed.
func fakeCloudHypervisor(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	argsFile := filepath.Join(binDir, "args")
	script := "#!/bin/sh\necho \"$@\" > " + argsFile + "\nexec sleep 600\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "cloud-hypervisor"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argsFile
}

func TestNewStartsAndStopsVM(t *testing.T) {
	argsFile := fakeCloudHypervisor(t)
	dir := t.TempDir()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	hostPort := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	spec := Spec{
		Name: "test",
		VM: vm.Spec{
			Kernel: "/k", CPUs: 1, MemoryBytes: 1 << 30,
			RootDisk: "/r", DataDisk: "/d", SeedDisk: "/s",
			APISocket:     filepath.Join(dir, "ch.sock"),
			VsockSocket:   filepath.Join(dir, "vsock.sock"),
			ConsoleSocket: filepath.Join(dir, "console.sock"),
		},
		Forwards: []Forward{{HostPort: hostPort, GuestPort: 22}},
		PIDFile:  filepath.Join(dir, "daemon.pid"),
		LockFile: filepath.Join(dir, "daemon.lock"),
	}

	d, err := New(closer.New(), spec, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)

	// A second daemon for the same VM must fail without touching the first one's files.
	_, err = New(closer.New(), spec, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already running")
	pidData, err := os.ReadFile(spec.PIDFile)
	require.NoError(t, err, "the PID file of the running daemon must be kept")
	assert.Equal(t, strconv.Itoa(os.Getpid())+"\n", string(pidData))
	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(hostPort)))
	require.NoError(t, err, "the forwarded port of the running daemon must stay open")
	_ = conn.Close()
	d.guestShutdownTimeout = 100 * time.Millisecond
	d.vmmShutdownTimeout = 100 * time.Millisecond

	assert.FileExists(t, spec.PIDFile)

	// The fake VMM was started with the spec arguments.
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(argsFile)
		return err == nil && len(data) > 0
	}, 5*time.Second, 10*time.Millisecond)

	// The forward port is listening.
	conn, err = net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(hostPort)))
	require.NoError(t, err)
	_ = conn.Close()

	// Closing falls back to killing the VMM (no agent, no API) and cleans up.
	require.NoError(t, d.Close())
	assert.NoFileExists(t, spec.PIDFile)
	select {
	case <-d.chExited:
	default:
		t.Fatal("cloud-hypervisor must have exited")
	}
}

func TestNewFailsOnBusyPortBeforeBoot(t *testing.T) {
	argsFile := fakeCloudHypervisor(t)
	dir := t.TempDir()

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer busy.Close()

	spec := Spec{
		Name: "test",
		VM: vm.Spec{
			Kernel: "/k", CPUs: 1, MemoryBytes: 1 << 30,
			RootDisk: "/r", DataDisk: "/d", SeedDisk: "/s",
			APISocket:     filepath.Join(dir, "ch.sock"),
			VsockSocket:   filepath.Join(dir, "vsock.sock"),
			ConsoleSocket: filepath.Join(dir, "console.sock"),
		},
		Forwards: []Forward{{HostPort: busy.Addr().(*net.TCPAddr).Port, GuestPort: 22}},
		PIDFile:  filepath.Join(dir, "daemon.pid"),
		LockFile: filepath.Join(dir, "daemon.lock"),
	}

	_, err = New(closer.New(), spec, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "listen on")
	assert.NoFileExists(t, argsFile, "cloud-hypervisor must not start when a port is busy")
	assert.NoFileExists(t, spec.PIDFile)
}

func TestForwardClosedOnDaemonClose(t *testing.T) {
	sock := echoHybridVsock(t, seed.VsockPort(22))

	cl := closer.New()
	d := &Daemon{
		Closer: cl,
		spec:   Spec{VM: vm.Spec{VsockSocket: sock}},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closer.Hook(cl, func(h closer.H) {
		h.OnClosing(func() { _ = ln.Close() })
	})
	closer.Routine(d.Closer, func() error {
		return d.acceptLoop(ln, Forward{GuestPort: 22})
	})

	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	_, err = io.WriteString(conn, "ping")
	require.NoError(t, err)
	buf := make([]byte, 4)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.ReadFull(conn, buf)
	require.NoError(t, err)

	// The client keeps the connection open; closing the daemon must still finish
	// and terminate the forwarded connection.
	require.NoError(t, cl.Close())
	_, err = conn.Read(buf)
	assert.Error(t, err, "forwarded connection must be closed")
}

// acceptResult is what fakeListener.Accept returns next.
type acceptResult struct {
	conn net.Conn
	err  error
}

// fakeListener returns the queued accept results in order.
type fakeListener struct {
	results chan acceptResult
	accepts int
}

func (l *fakeListener) Accept() (net.Conn, error) {
	l.accepts++
	r := <-l.results
	return r.conn, r.err
}

func (l *fakeListener) Close() error   { return nil }
func (l *fakeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

func TestAcceptLoopRetriesTemporaryErrors(t *testing.T) {
	sock := echoHybridVsock(t, seed.VsockPort(22))

	cl := closer.New()
	defer cl.Close()
	d := &Daemon{
		Closer: cl,
		spec:   Spec{VM: vm.Spec{VsockSocket: sock}},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	ln := &fakeListener{results: make(chan acceptResult, 8)}
	// Temporary errors, errors of the pending connection (accept(2)) and unknown ones are
	// retried: returning would stop the VM.
	for _, errno := range []syscall.Errno{syscall.EMFILE, syscall.EPROTO, syscall.EHOSTUNREACH, syscall.EINVAL} {
		ln.results <- acceptResult{err: &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", errno)}}
	}
	client, server := net.Pipe()
	defer client.Close()
	ln.results <- acceptResult{conn: server}

	chErr := make(chan error, 1)
	go func() { chErr <- d.acceptLoop(ln, Forward{HostPort: 2222, GuestPort: 22}) }()

	// The connection accepted after the errors is forwarded.
	require.NoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))
	_, err := io.WriteString(client, "ping")
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(client, buf)
	require.NoError(t, err)
	assert.Equal(t, "ping", string(buf))

	// Only a closed listener ends the loop.
	ln.results <- acceptResult{err: net.ErrClosed}
	select {
	case err = <-chErr:
		require.ErrorIs(t, err, net.ErrClosed)
		assert.Contains(t, err.Error(), "accept on port 2222")
	case <-time.After(5 * time.Second):
		t.Fatal("accept loop did not return on a closed listener")
	}
	assert.Equal(t, 6, ln.accepts)
}

func TestAcceptLoopBackoffEndsOnClose(t *testing.T) {
	cl := closer.New()
	d := &Daemon{Closer: cl, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

	ln := &fakeListener{results: make(chan acceptResult, 64)}
	for range 64 {
		ln.results <- acceptResult{err: syscall.ENFILE}
	}

	chErr := make(chan error, 1)
	go func() { chErr <- d.acceptLoop(ln, Forward{GuestPort: 22}) }()

	require.NoError(t, cl.Close())
	select {
	case err := <-chErr:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("accept loop did not return on close")
	}
}

// fakeVMMAPI serves the cloud-hypervisor API on a Unix socket and records the requests.
func fakeVMMAPI(t *testing.T, status int) (socket string, requests <-chan string) {
	t.Helper()
	socket = filepath.Join(t.TempDir(), "ch.sock")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)

	reqChan := make(chan string, 10)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		reqChan <- req.Method + " " + req.URL.Path
		w.WriteHeader(status)
	})}
	go func() {
		_ = server.Serve(ln) // Returns when the test closes the server.
	}()
	t.Cleanup(func() {
		_ = server.Close()
	})
	return socket, reqChan
}

func TestRequestGuestPowerOffFallsBackToPowerButton(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		wantErr bool
	}{
		{name: "power button pressed", status: http.StatusNoContent},
		{name: "power button failed", status: http.StatusInternalServerError, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiSocket, requests := fakeVMMAPI(t, tt.status)
			d := &Daemon{
				spec: Spec{VM: vm.Spec{
					// No agent listens on the vsock socket.
					VsockSocket: filepath.Join(t.TempDir(), "vsock.sock"),
					APISocket:   apiSocket,
				}},
				logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := d.requestGuestPowerOff(ctx)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			select {
			case req := <-requests:
				assert.Equal(t, "PUT /api/v1/vm.power-button", req)
			default:
				t.Fatal("the power button must be pressed")
			}
		})
	}
}

func TestNoVMStartedOnceClosing(t *testing.T) {
	argsFile := fakeCloudHypervisor(t)
	dir := t.TempDir()
	cl := closer.New()
	d := &Daemon{
		Closer: cl,
		spec: Spec{Name: "test", VM: vm.Spec{
			Kernel: "/k", CPUs: 1, MemoryBytes: 1 << 30,
			RootDisk: "/r", DataDisk: "/d", SeedDisk: "/s",
			APISocket:     filepath.Join(dir, "ch.sock"),
			VsockSocket:   filepath.Join(dir, "vsock.sock"),
			ConsoleSocket: filepath.Join(dir, "console.sock"),
		}},
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		chExited: make(chan struct{}),
	}
	// A stop request during the setup (SIGTERM before the VMM runs).
	require.NoError(t, cl.Close())

	err := d.startCloudHypervisor()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stopped before the VM was started")
	assert.NoFileExists(t, argsFile, "cloud-hypervisor must not run")
}

func TestVMMIsReapedWhileClosing(t *testing.T) {
	fakeCloudHypervisor(t)
	dir := t.TempDir()
	cl := closer.New()
	d := &Daemon{
		Closer: cl,
		spec: Spec{Name: "test", VM: vm.Spec{
			Kernel: "/k", CPUs: 1, MemoryBytes: 1 << 30,
			RootDisk: "/r", DataDisk: "/d", SeedDisk: "/s",
			APISocket:     filepath.Join(dir, "ch.sock"),
			VsockSocket:   filepath.Join(dir, "vsock.sock"),
			ConsoleSocket: filepath.Join(dir, "console.sock"),
		}},
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		chExited: make(chan struct{}),
	}
	require.NoError(t, d.startCloudHypervisor())
	// Closing starts now, before anything waits for the VMM: it must still be reaped.
	go func() { _ = cl.Close() }()
	require.NoError(t, d.chCmd.Process.Kill())
	select {
	case <-d.chExited:
	case <-time.After(5 * time.Second):
		t.Fatal("cloud-hypervisor was not reaped")
	}
}
