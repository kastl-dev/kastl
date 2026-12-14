package inventory

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/state"
)

// startFakeVMM runs a process with the given binary name and API socket argument and
// returns its PID. The process is killed when the test ends.
func startFakeVMM(t *testing.T, binary, socket string) int {
	t.Helper()
	script := filepath.Join(t.TempDir(), binary)
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nsleep 60\n"), 0o755))
	cmd := exec.Command(script, "--api-socket", "path="+socket)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill() // The test is over; the process may have exited already.
		_ = cmd.Wait()         // Reap it; the exit status does not matter.
	})
	// Start returns once execve is past the point of no return, but the kernel sets the
	// arguments of the new program a moment later.
	pid := cmd.Process.Pid
	require.Eventually(t, func() bool {
		cmdline, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
		return err == nil && usesAPISocket(cmdline, socket)
	}, 5*time.Second, time.Millisecond)
	return pid
}

// writePID writes pid into path.
func writePID(t *testing.T, path string, pid int) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(strconv.Itoa(pid)+"\n"), 0o600))
}

func TestScanLeftovers(t *testing.T) {
	ownPID := os.Getpid() // Alive, but not a cloud-hypervisor.
	tests := []struct {
		name      string
		setup     func(t *testing.T, paths state.Paths)
		wantCrash bool
		wantStray bool
		wantErr   bool
	}{
		{
			name:  "clean stop keeps logs only",
			setup: func(t *testing.T, paths state.Paths) { writeFile(t, paths.DaemonLog(), "bye\n") },
		},
		{
			name:      "stale daemon pid file",
			setup:     func(t *testing.T, paths state.Paths) { writePID(t, paths.PIDFile(), 999999999) },
			wantCrash: true,
		},
		{
			name:      "stale vmm pid file of a dead process",
			setup:     func(t *testing.T, paths state.Paths) { writePID(t, paths.VMMPIDFile(), 999999999) },
			wantCrash: true,
		},
		{
			name:      "corrupt vmm pid file",
			setup:     func(t *testing.T, paths state.Paths) { writeFile(t, paths.VMMPIDFile(), "garbage") },
			wantCrash: true,
		},
		{
			name:      "reused pid of another program",
			setup:     func(t *testing.T, paths state.Paths) { writePID(t, paths.VMMPIDFile(), ownPID) },
			wantCrash: true,
		},
		{
			name: "cloud-hypervisor of another VM",
			setup: func(t *testing.T, paths state.Paths) {
				writePID(t, paths.VMMPIDFile(), startFakeVMM(t, "cloud-hypervisor", paths.APISocket()+".other"))
			},
			wantCrash: true,
		},
		{
			name: "stray cloud-hypervisor of this VM",
			setup: func(t *testing.T, paths state.Paths) {
				writePID(t, paths.VMMPIDFile(), startFakeVMM(t, "cloud-hypervisor", paths.APISocket()))
			},
			wantCrash: true,
			wantStray: true,
		},
		{
			name: "stray KASTL_CLOUD_HYPERVISOR binary with another name",
			setup: func(t *testing.T, paths state.Paths) {
				writePID(t, paths.VMMPIDFile(), startFakeVMM(t, "ch-custom", paths.APISocket()))
			},
			wantCrash: true,
			wantStray: true,
		},
		{
			name: "unreadable daemon pid file",
			setup: func(t *testing.T, paths state.Paths) {
				require.NoError(t, os.Mkdir(paths.PIDFile(), 0o700))
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			roots := state.Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
			paths := roots.Paths("vm")
			require.NoError(t, paths.Ensure())
			tt.setup(t, paths)

			pid, crashed, stray, err := scanLeftovers(paths)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Zero(t, pid, "no daemon runs")
			assert.Equal(t, tt.wantCrash, crashed)
			assert.Equal(t, tt.wantStray, stray != 0)
		})
	}
}

// writeFile writes content into path.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func TestScanReportsLeftovers(t *testing.T) {
	roots := state.Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	newVM(t, roots, "crashed", filepath.Join(t.TempDir(), "deleted-project"))
	newVM(t, roots, "stray", filepath.Join(t.TempDir(), "deleted-project"))
	writePID(t, roots.Paths("crashed").PIDFile(), 999999999)
	strayPaths := roots.Paths("stray")
	pid := startFakeVMM(t, "cloud-hypervisor", strayPaths.APISocket())
	writePID(t, strayPaths.PIDFile(), 999999999)
	writePID(t, strayPaths.VMMPIDFile(), pid)
	// Only a runtime directory, e.g. after the data directory was deleted by hand.
	require.NoError(t, os.MkdirAll(roots.Paths("leftover").Runtime, 0o700))
	writePID(t, roots.Paths("leftover").PIDFile(), 999999999)

	inv, err := Scan(context.Background(), roots, &fakeImages{}, filepath.Join(t.TempDir(), "cache"), t.TempDir())
	require.NoError(t, err)
	byName := make(map[string]VM)
	for _, vm := range inv.VMs {
		byName[vm.Name] = vm
	}

	assert.True(t, byName["crashed"].Crashed)
	assert.Zero(t, byName["crashed"].StrayVMMPID)
	assert.False(t, byName["crashed"].Running())
	assert.True(t, byName["stray"].Crashed)
	assert.Equal(t, pid, byName["stray"].StrayVMMPID)
	assert.True(t, byName["leftover"].Crashed)
	assert.Equal(t, StateOrphaned, byName["leftover"].State)
	assert.Contains(t, byName["leftover"].Reason, "only runtime files left")

	plan := inv.PlanPrune()
	var pruned, skipped []string
	for _, vm := range plan.VMs {
		pruned = append(pruned, vm.Name)
	}
	for _, vm := range plan.Skipped {
		skipped = append(skipped, vm.Name)
	}
	assert.ElementsMatch(t, []string{"crashed", "leftover"}, pruned)
	assert.Equal(t, []string{"stray"}, skipped, "a VM whose cloud-hypervisor still runs is never pruned")

	err = RemoveVM(context.Background(), byName["stray"], &fakeImages{}, t.TempDir())
	assert.ErrorContains(t, err, "still runs")
	assert.DirExists(t, strayPaths.Data)
}

func TestUsesAPISocket(t *testing.T) {
	tests := []struct {
		name    string
		cmdline string
		want    bool
	}{
		{name: "match", cmdline: "cloud-hypervisor\x00--api-socket\x00path=/run/kastl/a/ch.sock\x00", want: true},
		{name: "other VM", cmdline: "cloud-hypervisor\x00--api-socket\x00path=/run/kastl/b/ch.sock\x00"},
		{name: "prefix only", cmdline: "cloud-hypervisor\x00--api-socket\x00path=/run/kastl/a/ch.sock.x\x00"},
		{name: "other option", cmdline: "cloud-hypervisor\x00--serial\x00path=/run/kastl/a/ch.sock\x00"},
		{name: "option without value", cmdline: "cloud-hypervisor\x00--api-socket\x00"},
		{name: "empty", cmdline: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, usesAPISocket([]byte(tt.cmdline), "/run/kastl/a/ch.sock"))
		})
	}
}
