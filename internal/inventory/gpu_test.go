package inventory

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/state"
	"github.com/kastl-dev/kastl/internal/vm"
)

func TestGPUsInUse(t *testing.T) {
	roots := state.Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	writeSpec := func(name string, gpus ...string) state.Paths {
		paths := roots.Paths(name)
		require.NoError(t, paths.Ensure())
		require.NoError(t, state.WriteJSON(paths.DaemonSpec(), daemon.Spec{Name: name, VM: vm.Spec{GPUs: gpus}}))
		return paths
	}
	writeClaim := func(name string, claim gpuClaim) {
		paths := roots.Paths(name)
		require.NoError(t, paths.Ensure())
		require.NoError(t, state.WriteJSON(GPUClaimFile(paths), claim))
	}
	ownStart, err := processStartTime(os.Getpid())
	require.NoError(t, err)

	// Stopped VM: its old spec does not count.
	writeSpec("stopped", "0000:01:00.0")
	// Daemon crashed, its cloud-hypervisor still holds the GPU.
	stray := writeSpec("stray", "0000:02:00.0")
	writePID(t, stray.VMMPIDFile(), startFakeVMM(t, "cloud-hypervisor", stray.APISocket()))
	// A start in progress: claim of this process. The VM lock is free: it is not probed.
	starting := roots.Paths("starting")
	require.NoError(t, starting.Ensure())
	require.NoError(t, ClaimGPUs(starting, []string{"0000:03:00.0"}))
	// A claim of a process that is gone.
	writeClaim("gone", gpuClaim{PID: 1 << 30, StartTime: ownStart, GPUs: []string{"0000:04:00.0"}})
	// A claim whose PID was reused: same PID, another start time.
	writeClaim("reused", gpuClaim{PID: os.Getpid(), StartTime: ownStart + 1, GPUs: []string{"0000:05:00.0"}})
	// A claim without a start time does not count.
	writeClaim("old", gpuClaim{PID: os.Getpid(), GPUs: []string{"0000:06:00.0"}})
	// A corrupt claim is ignored.
	corrupt := roots.Paths("corrupt")
	require.NoError(t, corrupt.Ensure())
	require.NoError(t, os.WriteFile(GPUClaimFile(corrupt), []byte("{"), 0o600))
	// A running VM whose spec cannot be parsed (e.g. another kastl version) is skipped.
	unparsable := roots.Paths("unparsable")
	require.NoError(t, unparsable.Ensure())
	require.NoError(t, os.WriteFile(unparsable.DaemonSpec(), []byte("{"), 0o600))
	writePID(t, unparsable.VMMPIDFile(), startFakeVMM(t, "cloud-hypervisor", unparsable.APISocket()))

	// Taking the VM lock of every VM proves that GPUsInUse holds none of them.
	for _, name := range []string{"stray", "starting", "gone", "reused", "old", "corrupt", "unparsable"} {
		lock, err := roots.Paths(name).LockVM()
		require.NoError(t, err)
		t.Cleanup(func() { _ = lock.Release() }) // Only held for the test.
	}

	inUse, err := GPUsInUse(roots)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"0000:02:00.0": "stray", "0000:03:00.0": "starting"}, inUse)

	// ClaimGPUs without addresses removes the claim, also when there is none.
	require.NoError(t, ClaimGPUs(starting, nil))
	assert.NoFileExists(t, GPUClaimFile(starting))
	require.NoError(t, ClaimGPUs(starting, nil))
	inUse, err = GPUsInUse(roots)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"0000:02:00.0": "stray"}, inUse)
}

func TestParseStartTime(t *testing.T) {
	fields := func(n int) string {
		values := make([]string, n)
		for i := range values {
			values[i] = strconv.Itoa(i + 3) // Field numbers, starting with 3 (state).
		}
		return strings.Join(values, " ")
	}
	tests := []struct {
		name    string
		stat    string
		want    uint64
		wantErr string
	}{
		{name: "plain", stat: "42 (kastl) " + fields(30), want: 22},
		{name: "command name with ) and spaces", stat: "42 (a) b (c)) " + fields(20), want: 22},
		{name: "no command name", stat: "42 kastl", wantErr: "no command name"},
		{name: "too few fields", stat: "42 (kastl) " + fields(19), wantErr: "19 fields"},
		{name: "not a number", stat: "42 (kastl) " + strings.Repeat("x ", 25), wantErr: "parse process start time"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseStartTime([]byte(tt.stat))
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	_, err := processStartTime(1 << 30)
	assert.ErrorContains(t, err, "read status of process")
	own, err := processStartTime(os.Getpid())
	require.NoError(t, err)
	assert.NotZero(t, own)
}

func TestGPUsInUseErrors(t *testing.T) {
	t.Run("unreadable roots", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, nil, 0o600))
		_, err := GPUsInUse(state.Roots{Data: file, Runtime: file})
		assert.Error(t, err)
	})
	t.Run("claim in a runtime directory that cannot be created", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, nil, 0o600))
		err := ClaimGPUs(state.Paths{Runtime: filepath.Join(file, "x")}, []string{"0000:01:00.0"})
		assert.ErrorContains(t, err, "create runtime directory")
	})
}
