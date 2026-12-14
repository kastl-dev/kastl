package agent

import (
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// ignoredSignals returns the SigIgn mask of a freshly executed child process.
func ignoredSignals(t *testing.T) uint64 {
	t.Helper()
	out, err := exec.Command("cat", "/proc/self/status").Output()
	require.NoError(t, err)
	for _, line := range strings.Split(string(out), "\n") {
		value, ok := strings.CutPrefix(line, "SigIgn:")
		if ok {
			mask, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64)
			require.NoError(t, err)
			return mask
		}
	}
	t.Fatal("SigIgn not found in /proc/self/status")
	return 0
}

func TestDropSignalsKeepsDefaultsInChildren(t *testing.T) {
	sigs := []unix.Signal{unix.SIGHUP, unix.SIGINT, unix.SIGTERM, unix.SIGPIPE}
	bit := func(sig unix.Signal) uint64 { return 1 << (uint(sig) - 1) }
	t.Cleanup(func() {
		for _, sig := range sigs {
			signal.Reset(sig)
		}
	})

	// Ignoring is inherited by children, which is the bug dropSignals avoids.
	signal.Ignore(unix.SIGINT)
	require.NotZero(t, ignoredSignals(t)&bit(unix.SIGINT), "precondition: ignored signals are inherited")

	dropSignals(unix.SIGHUP, unix.SIGINT, unix.SIGTERM, unix.SIGPIPE)
	mask := ignoredSignals(t)
	for _, sig := range sigs {
		assert.Zero(t, mask&bit(sig), "%v must have its default action in children", sig)
	}
}
