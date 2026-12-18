package daemon

import (
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/logcap"
	"github.com/kastl-dev/kastl/internal/vm"
)

// consoleDaemon returns a daemon with just what readConsole needs.
func consoleDaemon(t *testing.T) *Daemon {
	t.Helper()
	dir, err := os.MkdirTemp("", "kc") // Short: Unix socket paths are limited.
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return &Daemon{
		spec:        Spec{VM: vm.Spec{ConsoleSocket: filepath.Join(dir, "console.sock")}},
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		chExited:    make(chan struct{}),
		consoleDone: make(chan struct{}),
	}
}

func TestReadConsole(t *testing.T) {
	d := consoleDaemon(t)
	logPath := filepath.Join(t.TempDir(), "console.log")
	log, err := logcap.Open(logPath, logcap.DefaultLimit)
	require.NoError(t, err)
	go d.readConsole(log)

	// The socket appears only after a while (cloud-hypervisor still starting).
	time.Sleep(3 * consoleRetryInterval)
	listener, err := net.Listen("unix", d.spec.VM.ConsoleSocket)
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()

	// A first connection that cloud-hypervisor drops, then the one that stays.
	conn, err := listener.Accept()
	require.NoError(t, err)
	_, err = conn.Write([]byte("boot\n"))
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	conn, err = listener.Accept()
	require.NoError(t, err)
	_, err = conn.Write([]byte("login\n"))
	require.NoError(t, err)

	// The reader never writes: that would be input to the guest's serial port.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
	n, err := conn.Read(make([]byte, 1))
	assert.Zero(t, n)
	assert.ErrorIs(t, err, os.ErrDeadlineExceeded)

	// cloud-hypervisor exits: its socket closes, the reader ends.
	close(d.chExited)
	require.NoError(t, conn.Close())
	select {
	case <-d.consoleDone:
	case <-time.After(5 * time.Second):
		t.Fatal("console reader did not end")
	}
	require.NoError(t, log.Close())
	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Equal(t, "boot\nlogin\n", string(data))
}

func TestReadConsoleNoSocket(t *testing.T) {
	d := consoleDaemon(t)
	log, err := logcap.Open(filepath.Join(t.TempDir(), "console.log"), logcap.DefaultLimit)
	require.NoError(t, err)
	go d.readConsole(log)

	// cloud-hypervisor exits before it created the socket: the reader still ends.
	close(d.chExited)
	d.waitConsole(5 * time.Second)
	select {
	case <-d.consoleDone:
	default:
		t.Fatal("console reader did not end")
	}
	require.NoError(t, log.Close())
}

func TestWaitConsoleWithoutReader(t *testing.T) {
	d := &Daemon{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	start := time.Now()
	d.waitConsole(time.Minute)
	assert.Less(t, time.Since(start), time.Second, "returns at once")
}

// captureEnv makes the test binary act as a daemon whose output is captured (TestMain,
// TestCaptureOutput): its value is the log path, captureModeEnv what to do.
const (
	captureEnv     = "KASTL_TEST_CAPTURE_LOG"
	captureModeEnv = "KASTL_TEST_CAPTURE_MODE"
)

// runCaptureChild captures its output into path, writes to stdout and stderr, starts a
// child that writes too, and ends as mode says: "exit" or "panic".
func runCaptureChild(path, mode string) int {
	stop, err := CaptureOutput(path)
	if err != nil {
		_, _ = os.Stdout.WriteString("capture failed: " + err.Error() + "\n") // Goes to the test's pipe.
		return 2
	}
	_, _ = os.Stdout.WriteString("daemon stdout\n")
	_, _ = os.Stderr.WriteString("daemon stderr\n")
	fd2, _ := os.Readlink("/proc/self/fd/2")
	_, _ = os.Stderr.WriteString("descriptor 2: " + fd2 + "\n")
	child := exec.Command("sh", "-c", "echo child stdout; echo child stderr >&2")
	child.Stdout, child.Stderr = os.Stderr, os.Stderr
	_ = child.Run()
	if mode == "panic" {
		panic("daemon crashed")
	}
	_, _ = os.Stderr.WriteString("last line\n")
	stop()
	_, _ = os.Stderr.WriteString("after stop\n")
	return 0
}

func runCapture(t *testing.T, mode string) (string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "daemon.log")
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), captureEnv+"="+path, captureModeEnv+"="+mode)
	out, err := cmd.CombinedOutput()
	assert.Empty(t, string(out), "nothing reaches the original output")
	data, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	return string(data), err
}

func TestCaptureOutput(t *testing.T) {
	content, err := runCapture(t, "exit")
	require.NoError(t, err)
	for _, line := range []string{"daemon stdout", "daemon stderr", "child stdout", "child stderr", "last line",
		"descriptor 2: /dev/null"} { // A fatal error never blocks on the pipe.
		assert.Contains(t, content, line+"\n")
	}
	assert.NotContains(t, content, "after stop")
	assert.True(t, strings.HasSuffix(content, "last line\n"), "stop waits for the last line")
}

func TestCaptureOutputPanic(t *testing.T) {
	content, err := runCapture(t, "panic")
	require.Error(t, err)
	assert.Contains(t, content, "child stdout\n")
	assert.Contains(t, content, "panic: daemon crashed", "crash output goes to the log file directly")
}

func TestCaptureOutputError(t *testing.T) {
	_, err := CaptureOutput(filepath.Join(t.TempDir(), "missing", "daemon.log"))
	assert.ErrorContains(t, err, "open log")
}
