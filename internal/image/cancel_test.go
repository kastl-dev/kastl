package image

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseStatGroup(t *testing.T) {
	tests := []struct {
		name    string
		stat    string
		want    int
		wantErr bool
	}{
		{name: "plain", stat: "1234 (podman) S 1 1230 1230 0 -1", want: 1230},
		{name: "name with spaces and parentheses", stat: "1234 (a) S (b c)) S 7 99 99 0", want: 99},
		{name: "no command name", stat: "1234 podman S 1 1230", wantErr: true},
		{name: "too short", stat: "1234 (podman) S 1", wantErr: true},
		{name: "group not a number", stat: "1234 (podman) S 1 x 1230", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseStatGroup([]byte(tt.stat))
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsBuildahRuntime(t *testing.T) {
	assert.True(t, isBuildahRuntime("buildah-oci-runtime"))
	assert.True(t, isBuildahRuntime("buildah-chroot-runtime"))
	assert.False(t, isBuildahRuntime("podman"))
	assert.False(t, isBuildahRuntime("/usr/bin/buildah-oci-runtime"))
}

// lockedBuffer is a bytes.Buffer safe for the command's writes and the test's reads.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startRuntime is a bash snippet that starts a fake RUN step runtime (bash with argv[0]
// buildah-oci-runtime, which ends its step on SIGTERM unless it is ignored) in the
// background and prints "runtime <pid>" once it runs under that name. Not sleep itself:
// busybox picks its applet by argv[0].
const startRuntime = `(exec -a buildah-oci-runtime bash -c 'sleep 1000 & step=$!; trap "kill $step; exit 143" TERM; wait') &
runtime=$!
until tr '\0' ' ' < /proc/$runtime/cmdline | grep -q '^buildah-oci-runtime '; do sleep 0.01; done
echo "runtime $runtime"
`

// runGroupCancelled runs script with bash through runGroup, cancels it once its output
// contains ready and returns the output, how long the stop took and the error.
func runGroupCancelled(t *testing.T, timeouts groupStopTimeouts, script, ready string) (string, time.Duration, error) {
	t.Helper()
	_, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed")
	}

	ctx, cancel := context.WithCancel(context.Background())
	var out lockedBuffer
	result := make(chan error, 1)
	go func() {
		result <- runGroup(ctx, timeouts, &out, "bash", "-c", script)
	}()
	waited := false
	t.Cleanup(func() {
		// Never leave the script running when the test failed before it stopped.
		cancel()
		if !waited {
			<-result
		}
	})
	require.Eventually(t, func() bool { return strings.Contains(out.String(), ready) },
		10*time.Second, 10*time.Millisecond, "output: %s", out.String())

	started := time.Now()
	cancel()
	select {
	case err = <-result:
		waited = true
	case <-time.After(30 * time.Second):
		t.Fatal("runGroup did not return after the cancellation")
	}
	return out.String(), time.Since(started), err
}

// runtimePID returns the PID printed by startRuntime.
func runtimePID(t *testing.T, out string) int {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		pid, found := strings.CutPrefix(line, "runtime ")
		if found {
			n, err := strconv.Atoi(pid)
			require.NoError(t, err)
			return n
		}
	}
	t.Fatalf("no runtime PID in output: %s", out)
	return 0
}

// requireGone fails unless process pid ends (or is a zombie) soon.
func requireGone(t *testing.T, pid int) {
	t.Helper()
	require.Eventually(t, func() bool {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			return true
		}
		end := bytes.LastIndexByte(stat, ')')
		return end >= 0 && bytes.HasPrefix(bytes.TrimSpace(stat[end+1:]), []byte("Z"))
	}, 5*time.Second, 10*time.Millisecond, "process %d still runs", pid)
}

func TestRunGroupStopsTheRuntimeFirst(t *testing.T) {
	// Like podman: the parent survives SIGTERM, fails the step once the runtime is gone
	// and cleans up. A group SIGTERM would not end it before the long group timeout.
	script := startRuntime + `trap '' TERM
wait $runtime
echo "step failed, cleaned up"
exit 1
`
	out, took, err := runGroupCancelled(t, groupStopTimeouts{Step: 20 * time.Second, Group: 20 * time.Second, Output: time.Second}, script, "runtime ")

	assert.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, out, "step failed, cleaned up")
	assert.Less(t, took, 10*time.Second)
	requireGone(t, runtimePID(t, out))
}

func TestRunGroupTerminatesTheGroupWithoutRuntime(t *testing.T) {
	// No RUN step: the step timeout must not apply, the group gets SIGTERM at once.
	out, took, err := runGroupCancelled(t, groupStopTimeouts{Step: 20 * time.Second, Group: 20 * time.Second, Output: time.Second},
		"echo ready; sleep 1000 & wait", "ready")

	assert.ErrorIs(t, err, context.Canceled)
	assert.Less(t, took, 10*time.Second, out)
}

func TestRunGroupKillsTheGroupLast(t *testing.T) {
	// Parent and runtime ignore SIGTERM (it is inherited): only SIGKILL ends them.
	script := "trap '' TERM\n" + startRuntime + "wait $runtime\n"
	out, took, err := runGroupCancelled(t, groupStopTimeouts{Step: 200 * time.Millisecond, Group: 200 * time.Millisecond, Output: time.Second}, script, "runtime ")

	assert.ErrorIs(t, err, context.Canceled)
	assert.GreaterOrEqual(t, took, 400*time.Millisecond)
	requireGone(t, runtimePID(t, out))
}

func TestRunGroupResult(t *testing.T) {
	err := runGroup(context.Background(), groupStopTimeouts{}, &bytes.Buffer{}, "true")
	require.NoError(t, err)

	err = runGroup(context.Background(), groupStopTimeouts{}, &bytes.Buffer{}, "false")
	var exitErr *exec.ExitError
	require.True(t, errors.As(err, &exitErr), "error: %v", err)
	assert.Equal(t, 1, exitErr.ExitCode())

	err = runGroup(context.Background(), groupStopTimeouts{}, &bytes.Buffer{}, "/nonexistent/command")
	assert.ErrorIs(t, err, syscall.ENOENT)
}

func TestRunGroupDoesNotWaitForeverForTheOutput(t *testing.T) {
	_, err := exec.LookPath("setsid")
	if err != nil {
		t.Skip("setsid not installed")
	}
	// Like a RUN step: a process in a session of its own keeps the output pipe open after
	// the command ended.
	var out lockedBuffer
	started := time.Now()
	err = runGroup(context.Background(), groupStopTimeouts{Output: 200 * time.Millisecond}, &out,
		"sh", "-c", `setsid sleep 1000 & echo "holder $!"`)
	took := time.Since(started)
	holder, found := strings.CutPrefix(strings.TrimSpace(out.String()), "holder ")
	if found {
		pid, convErr := strconv.Atoi(holder)
		if convErr == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL) // Only cleanup; the assertions below decide.
		}
	}

	require.True(t, found, "output: %s", out.String())
	assert.ErrorIs(t, err, exec.ErrWaitDelay)
	assert.Less(t, took, 10*time.Second)
}
