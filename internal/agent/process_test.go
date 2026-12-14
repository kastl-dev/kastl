package agent

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// newTestReaper returns a reaper whose reapAll the test calls itself.
func newTestReaper(t *testing.T) *reaper {
	t.Helper()
	r := newReaper(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() {
		signal.Stop(r.sigChan)
	})
	return r
}

// waitExited blocks until the child pid has exited, without reaping it.
func waitExited(t *testing.T, pid int) {
	t.Helper()
	var info unix.Siginfo
	err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
	require.NoError(t, err)
}

func TestReaperDeliversStatus(t *testing.T) {
	tests := []struct {
		name       string
		script     string
		wantStatus int
		wantSignal unix.Signal
	}{
		{name: "success", script: "exit 0"},
		{name: "exit code", script: "exit 7", wantStatus: 7},
		{name: "signal", script: "kill -KILL $$", wantStatus: -1, wantSignal: unix.SIGKILL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newTestReaper(t)
			cmd := exec.Command("/bin/sh", "-c", tt.script)
			status, err := r.start(cmd)
			require.NoError(t, err)

			waitExited(t, cmd.Process.Pid)
			r.reapAll()

			select {
			case ws := <-status:
				assert.Equal(t, tt.wantStatus, ws.ExitStatus())
				if tt.wantSignal != 0 {
					assert.True(t, ws.Signaled())
					assert.Equal(t, tt.wantSignal, ws.Signal())
				}
			default:
				t.Fatal("no status delivered")
			}
			r.mx.Lock()
			assert.Empty(t, r.waiters)
			r.mx.Unlock()
		})
	}
}

func TestReaperDiscardsOrphanStatus(t *testing.T) {
	r := newTestReaper(t)

	// A process not started through the reaper, like an orphan reparented to PID 1.
	orphan := exec.Command("/bin/sh", "-c", "exit 9")
	require.NoError(t, orphan.Start())
	waitExited(t, orphan.Process.Pid)
	r.reapAll()

	var ws unix.WaitStatus
	_, err := unix.Wait4(orphan.Process.Pid, &ws, unix.WNOHANG, nil)
	assert.ErrorIs(t, err, unix.ECHILD, "orphan reaped")

	// A new child gets its own status, never a leftover one.
	cmd := exec.Command("/bin/sh", "-c", "exit 4")
	status, err := r.start(cmd)
	require.NoError(t, err)
	select {
	case ws := <-status:
		t.Fatalf("status %d delivered before the child was reaped", ws.ExitStatus())
	default:
	}
	waitExited(t, cmd.Process.Pid)
	r.reapAll()
	assert.Equal(t, 4, (<-status).ExitStatus())
}

func TestReaperStartError(t *testing.T) {
	r := newTestReaper(t)
	_, err := r.start(exec.Command("/nonexistent/binary"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "start /nonexistent/binary")
	assert.Empty(t, r.waiters)
}

func TestReaperConcurrentReaping(t *testing.T) {
	// Children exiting immediately are often reaped before start registered the waiter.
	r := startTestReaper(t)
	for i := 0; i < 50; i++ {
		status, err := r.start(exec.Command("/bin/true"))
		require.NoError(t, err)
		select {
		case ws := <-status:
			require.Equal(t, 0, ws.ExitStatus())
		case <-time.After(5 * time.Second):
			t.Fatalf("child %d: no status delivered", i)
		}
	}
}

func TestMaybeCgroupStartError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "busy", err: &os.PathError{Op: "fork/exec", Path: sshdBinary, Err: unix.EBUSY}, want: true},
		{name: "not supported", err: &os.PathError{Op: "fork/exec", Path: sshdBinary, Err: unix.EOPNOTSUPP}, want: true},
		{name: "access", err: &os.PathError{Op: "fork/exec", Path: sshdBinary, Err: unix.EACCES}, want: true},
		{name: "permission", err: &os.PathError{Op: "fork/exec", Path: sshdBinary, Err: unix.EPERM}, want: true},
		{name: "bad fd", err: &os.PathError{Op: "fork/exec", Path: sshdBinary, Err: unix.EBADF}, want: true},
		{name: "removed cgroup", err: &os.PathError{Op: "fork/exec", Path: sshdBinary, Err: unix.ENOENT}, want: true},
		{name: "wrapped", err: fmt.Errorf("start sshd: %w", &os.PathError{Op: "fork/exec", Err: unix.EINVAL}), want: true},
		{name: "again", err: &os.PathError{Op: "fork/exec", Path: sshdBinary, Err: unix.EAGAIN}},
		{name: "no memory", err: &os.PathError{Op: "fork/exec", Path: sshdBinary, Err: unix.ENOMEM}},
		{name: "lookup", err: &exec.Error{Name: "sshd", Err: exec.ErrNotFound}},
		{name: "other", err: errors.New("other")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, maybeCgroupStartError(tt.err))
		})
	}
}

func TestCgroupStartErrorFromRuntime(t *testing.T) {
	// A directory that is not a cgroup makes clone3 fail; the error must be recognized.
	dir, err := os.Open(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = dir.Close() // Read-only directory.
	})

	cmd := exec.Command("/bin/true")
	cmd.SysProcAttr = cgroupAttr(dir)
	err = cmd.Start()
	require.Error(t, err)
	assert.True(t, maybeCgroupStartError(err), "error: %v", err)

	// A missing binary without a cgroup fails the same way, so the caller must confirm.
	err = exec.Command("/nonexistent/binary").Start()
	require.Error(t, err)
	assert.True(t, maybeCgroupStartError(err))
}
