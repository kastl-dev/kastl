package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/state"
)

func TestTwoClonesWithSameName(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	newClone := func() string {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, config.Dir), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, config.File), []byte("name: kastl\n"), 0o644))
		return dir
	}
	// load simulates running a command in dir and binding the VM like 'kastl start'.
	load := func(dir string) *workspace {
		t.Chdir(dir)
		ws, err := loadWorkspace("")
		require.NoError(t, err)
		require.NoError(t, ws.Paths.Ensure())
		require.NoError(t, ws.Paths.BindWorkspace(ws.Dir))
		return ws
	}

	a, b := newClone(), newClone()
	wsA, wsB := load(a), load(b)
	assert.Equal(t, "kastl", wsA.ID)
	assert.Equal(t, "kastl-2", wsB.ID)
	assert.NotEqual(t, wsA.Paths.Data, wsB.Paths.Data, "separate data disks")

	portA, err := wsA.sshPort()
	require.NoError(t, err)
	portB, err := wsB.sshPort()
	require.NoError(t, err)
	assert.NotEqual(t, portA, portB, "separate SSH ports")

	// Running a command again in each clone finds the same VM.
	assert.Equal(t, "kastl", load(a).ID)
	assert.Equal(t, "kastl-2", load(b).ID)
	again, err := load(b).sshPort()
	require.NoError(t, err)
	assert.Equal(t, portB, again, "the port is kept")
}

func TestWorkspaceOverride(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.File), []byte("name: proj\nvm:\n  cpus: 2\n"), 0o644))
	t.Chdir(dir)
	overridePath := filepath.Join(configHome, "kastl/vms/proj.yaml")
	ownerPath := filepath.Join(configHome, "kastl/vms/proj.workspace")

	tests := []struct {
		name     string
		override string
		// owner is the recorded project of the override: "" none, "self" this one.
		owner       string
		wantCPUs    int
		wantSummary string
		wantErr     string
	}{
		{name: "no override", wantCPUs: 2},
		{name: "valid override", override: "vm:\n  cpus: 8\n", owner: "self", wantCPUs: 8, wantSummary: "cpus 8"},
		{name: "invalid override keeps the project config", override: "vm:\n  cpus: lots\n", owner: "self", wantCPUs: 2, wantErr: "kastl config edit"},
		{name: "override of another project", override: "vm:\n  cpus: 8\n", owner: "/elsewhere", wantCPUs: 2, wantErr: "belongs to the project /elsewhere"},
		{name: "leftover of a destroyed VM", override: "env:\n  TOKEN: x\n", wantCPUs: 2, wantErr: "left over from a destroyed VM"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, os.RemoveAll(overridePath))
			require.NoError(t, os.RemoveAll(ownerPath))
			if tt.override != "" {
				require.NoError(t, createOverride(overridePath))
				require.NoError(t, os.WriteFile(overridePath, []byte(tt.override), 0o600))
			}
			switch tt.owner {
			case "":
			case "self":
				require.NoError(t, config.BindOverride("proj", state.CanonicalWorkspace(dir)))
			default:
				require.NoError(t, config.BindOverride("proj", tt.owner))
			}

			ws, err := loadWorkspace("")
			require.NoError(t, err, "loading never fails because of the override")
			assert.Equal(t, overridePath, ws.OverridePath)
			assert.Equal(t, tt.wantCPUs, ws.Cfg.VM.CPUs)
			assert.Equal(t, tt.wantSummary, ws.overrideSummary())
			assert.Empty(t, ws.Cfg.Env, "no environment from a foreign override")

			err = ws.requireValidOverride()
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.ErrorContains(t, ws.start(context.Background(), startOptions{}), tt.wantErr, "start refuses")
				assert.ErrorContains(t, ws.build(context.Background(), false, false), tt.wantErr, "build refuses")
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestWorkspaceOverrideWrittenByHand(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.File), []byte("name: proj\n"), 0o644))
	t.Chdir(dir)
	overridePath := filepath.Join(configHome, "kastl/vms/proj.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(overridePath), 0o700))
	require.NoError(t, os.WriteFile(overridePath, []byte("vm:\n  cpus: 8\n"), 0o600))

	// Written by hand, without owner: the VM is bound to the project, so the override is its own.
	ws, err := loadWorkspace("")
	require.NoError(t, err)
	require.NoError(t, ws.claim())
	ws, err = loadWorkspace("")
	require.NoError(t, err)
	require.NoError(t, ws.requireValidOverride())
	assert.Equal(t, 8, ws.Cfg.VM.CPUs)
	owner, err := config.OverrideOwner("proj")
	require.NoError(t, err)
	assert.Equal(t, ws.Dir, owner, "recorded for the next time")
}

func TestWorkspaceThroughSymlinkIsCanonical(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	dir := filepath.Join(t.TempDir(), "real")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.File), []byte("name: proj\n"), 0o644))
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))
	t.Chdir(link)

	ws, err := loadWorkspace("")
	require.NoError(t, err)
	assert.Equal(t, state.CanonicalWorkspace(dir), ws.Dir, "the guest repository is named after the real folder")
}

func TestEditOverrideClaimsVM(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "") // Without an editor only the file is created.

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.File), []byte("name: proj\n"), 0o644))
	t.Chdir(dir)

	ws, err := loadWorkspace("")
	require.NoError(t, err)
	require.NoError(t, ws.editOverride())
	assert.FileExists(t, ws.OverridePath)

	// The VM is bound to the workspace, so prune does not treat the override as orphaned.
	bound, err := ws.Paths.Workspace()
	require.NoError(t, err)
	assert.Equal(t, ws.Dir, bound)
}

func TestCreateOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kastl/vms/proj.yaml")
	require.NoError(t, createOverride(path))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, config.OverrideTemplate, string(data))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// An existing file is kept.
	require.NoError(t, os.WriteFile(path, []byte("vm:\n  cpus: 4\n"), 0o600))
	require.NoError(t, createOverride(path))
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "vm:\n  cpus: 4\n", string(data))
}

func TestLoadWorkspaceByVMID(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	project := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(project, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(project, config.File), []byte("name: proj\n"), 0o644))

	// Bind the VM like 'kastl start' in the project.
	t.Chdir(project)
	bound, err := loadWorkspace("")
	require.NoError(t, err)
	require.NoError(t, bound.Paths.Ensure())
	require.NoError(t, bound.Paths.BindWorkspace(bound.Dir))

	// From anywhere else the VM is found by its ID.
	t.Chdir(t.TempDir())
	ws, err := loadWorkspace("proj")
	require.NoError(t, err)
	assert.Equal(t, "proj", ws.ID)
	assert.Equal(t, bound.Dir, ws.Dir)

	_, err = loadWorkspace("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--vm", "outside a project the error points to --vm")

	tests := []struct {
		name    string
		vmID    string
		wantErr string
	}{
		{name: "unknown VM", vmID: "other", wantErr: `VM "other" not found`},
		{name: "path traversal", vmID: "../proj", wantErr: "--vm"},
		{name: "empty path element", vmID: "proj/..", wantErr: "--vm"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadWorkspace(tt.vmID)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}

	// A VM whose project folder is gone points to destroy by ID.
	require.NoError(t, os.Remove(filepath.Join(project, config.File)))
	_, err = loadWorkspace("proj")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kastl destroy --vm proj")
}

func TestLoadWorkspaceDirAfterDestroy(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	project := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(project, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(project, config.File), []byte("name: proj\n"), 0o644))

	t.Chdir(project)
	bound, err := loadWorkspace("")
	require.NoError(t, err)
	require.NoError(t, bound.Paths.Ensure())
	require.NoError(t, bound.Paths.BindWorkspace(bound.Dir))
	t.Chdir(t.TempDir())

	// What destroy deletes: the data directory including the workspace binding.
	require.NoError(t, os.RemoveAll(bound.Paths.Data))
	_, err = loadWorkspace("proj")
	require.Error(t, err, "the ID cannot be resolved without the binding")

	// 'destroy --recreate' reloads from the project folder instead.
	ws, err := loadWorkspaceDir(bound.Roots, bound.Dir, "")
	require.NoError(t, err)
	assert.Equal(t, "proj", ws.ID)
	assert.Equal(t, bound.Dir, ws.Dir)

	_, err = loadWorkspaceDir(bound.Roots, t.TempDir(), "")
	require.Error(t, err, "a folder without config is no workspace")
}

func TestRunSanitized(t *testing.T) {
	tests := []struct {
		name       string
		script     string
		wantStdout string
		wantStderr string
		wantCode   int
	}{
		{name: "plain output", script: `echo out; echo err >&2`, wantStdout: "out\n", wantStderr: "err\n"},
		{name: "partial last line is flushed", script: `printf 'a\nb'`, wantStdout: "a\nb\n"},
		{name: "exit code is kept", script: `echo out; exit 3`, wantStdout: "out\n", wantCode: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := runSanitized(exec.Command("sh", "-c", tt.script), &stdout, &stderr)
			if tt.wantCode != 0 {
				var exitErr *exec.ExitError
				require.True(t, errors.As(err, &exitErr), "got %v", err)
				assert.Equal(t, tt.wantCode, exitErr.ExitCode())
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantStdout, stdout.String())
			assert.Equal(t, tt.wantStderr, stderr.String())
		})
	}

	// Escape sequences (here OSC 52, clipboard write) never reach the terminal.
	var stdout, stderr bytes.Buffer
	err := runSanitized(exec.Command("sh", "-c", `printf 'x\033]52;c;Zm9v\007y\n'; printf '\033[2J\n' >&2`), &stdout, &stderr)
	require.NoError(t, err)
	assert.False(t, strings.ContainsAny(stdout.String()+stderr.String(), "\x1b\x07"))
	assert.True(t, strings.HasPrefix(stdout.String(), "x"))

	err = runSanitized(exec.Command(filepath.Join(t.TempDir(), "missing")), &stdout, &stderr)
	require.Error(t, err)
}

func TestRemoteExitError(t *testing.T) {
	tests := []struct {
		name     string
		script   string
		wantCode int // Exit code of kastl; 0 for success.
		wantMsg  string
	}{
		{name: "success", script: "true"},
		{name: "remote status is passed on", script: "exit 3", wantCode: 3},
		{name: "ssh failure status is passed on", script: "exit 255", wantCode: 255},
		{name: "killed by a signal is an error", script: "kill -KILL $$", wantCode: 1, wantMsg: "run "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command("sh", "-c", tt.script)
			err := remoteExitError(cmd.Path, cmd.Run())
			var stderr bytes.Buffer
			assert.Equal(t, tt.wantCode, exitCode(err, &stderr))
			if tt.wantMsg == "" {
				assert.Empty(t, stderr.String(), "the remote command printed its own error")
			} else {
				assert.Contains(t, stderr.String(), tt.wantMsg)
			}
		})
	}

	err := remoteExitError("ssh", errors.New("exec: not found"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "run ssh")
}

func TestSSHPortAvoidsForwardPorts(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	// The derived port and the next one are forwarded by the VM itself.
	derived := config.DerivePort("proj")
	first, end := config.SSHPortRange()
	next := derived + 1
	if next >= end {
		next = first
	}
	project := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(project, config.Dir), 0o755))
	cfg := fmt.Sprintf("name: proj\nnetwork:\n  forwardPorts: [%d, %d]\n", derived, next)
	require.NoError(t, os.WriteFile(filepath.Join(project, config.File), []byte(cfg), 0o644))
	t.Chdir(project)

	ws, err := loadWorkspace("")
	require.NoError(t, err)
	port, err := ws.sshPort()
	require.NoError(t, err)
	assert.NotContains(t, ws.Cfg.Network.ForwardPorts, port)
	assert.GreaterOrEqual(t, port, first)
	assert.Less(t, port, end)
	stored, err := ws.Paths.StoredSSHPort()
	require.NoError(t, err)
	assert.Equal(t, port, stored, "the port is kept")

	again, err := ws.sshPort()
	require.NoError(t, err)
	assert.Equal(t, port, again)

	// A stored port that the VM forwards itself later is replaced (VM not running).
	ws.Cfg.Network.ForwardPorts = append(ws.Cfg.Network.ForwardPorts, port)
	replaced, err := ws.sshPort()
	require.NoError(t, err)
	assert.NotContains(t, ws.Cfg.Network.ForwardPorts, replaced)

	// An explicit ssh.port is used as is; start refuses a collision.
	ws.Cfg.SSH.Port = derived
	explicit, err := ws.sshPort()
	require.NoError(t, err)
	assert.Equal(t, derived, explicit)
	err = checkPortsFree(explicit, ws.sshPortHint(), ws.Cfg.Network.ForwardPorts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forwardPorts")
}

func TestRequireClaimed(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.File), []byte("name: proj\n"), 0o644))
	t.Chdir(dir)

	ws, err := loadWorkspace("")
	require.NoError(t, err)
	require.Error(t, ws.requireClaimed(), "not bound yet")
	require.NoError(t, ws.claim())
	require.NoError(t, ws.requireClaimed())

	// A concurrent destroy removed the data directory while start waited for the lock.
	require.NoError(t, os.RemoveAll(ws.Paths.Data))
	err = ws.requireClaimed()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "destroyed or claimed by another project meanwhile")
}

func TestWorkspaceWithSeveralVMs(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	dir := filepath.Join(t.TempDir(), "proj")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.File), []byte("name: proj\n"), 0o644))
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))
	roots, err := state.NewRoots()
	require.NoError(t, err)
	for id, bound := range map[string]string{"proj": dir, "proj-2": link} { // link became a symlink later.
		require.NoError(t, roots.Paths(id).Ensure())
		require.NoError(t, os.WriteFile(roots.Paths(id).WorkspaceFile(), []byte(bound+"\n"), 0o600))
	}
	t.Chdir(dir)

	_, err = loadWorkspace("")
	require.ErrorIs(t, err, state.ErrSeveralVMs)

	// --vm reaches each of them, e.g. to destroy the surplus one.
	for _, id := range []string{"proj", "proj-2"} {
		ws, err := loadWorkspace(id)
		require.NoError(t, err, id)
		assert.Equal(t, id, ws.ID)
	}
}

func TestApplyOverrideAgain(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.File), []byte("name: proj\nvm:\n  cpus: 2\n"), 0o644))
	t.Chdir(dir)
	source := t.TempDir()
	overridePath := filepath.Join(configHome, "kastl/vms/proj.yaml")
	require.NoError(t, createOverride(overridePath))
	require.NoError(t, config.BindOverride("proj", state.CanonicalWorkspace(dir)))

	write := func(content string) {
		require.NoError(t, os.WriteFile(overridePath, []byte(content), 0o600))
	}
	write(fmt.Sprintf("vm:\n  cpus: 8\nmounts:\n  - source: %s\n    target: /opt/data\n", source))
	ws, err := loadWorkspace("")
	require.NoError(t, err)
	require.NoError(t, ws.requireValidOverride())
	require.Len(t, ws.Cfg.Mounts, 1)

	tests := []struct {
		name       string
		override   string
		wantCPUs   int
		wantMounts int
		wantErr    string
	}{
		{name: "unchanged override applies once", override: fmt.Sprintf("vm:\n  cpus: 8\nmounts:\n  - source: %s\n    target: /opt/data\n", source), wantCPUs: 8, wantMounts: 1},
		{name: "removed entries are gone", override: "vm:\n  cpus: 4\n", wantCPUs: 4},
		{name: "invalid override leaves the repository config", override: "vm:\n  cpus: lots\n", wantCPUs: 2, wantErr: "kastl config edit"},
		{name: "empty override", override: "", wantCPUs: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			write(tt.override)
			ws.applyOverride()
			err := ws.requireValidOverride()
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, ws.Override)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantCPUs, ws.Cfg.VM.CPUs)
			assert.Len(t, ws.Cfg.Mounts, tt.wantMounts)
			assert.Equal(t, 2, ws.RepoCfg.VM.CPUs, "the repository config is never changed")
			assert.Empty(t, ws.RepoCfg.Mounts)
		})
	}

	// Changes to the effective config do not reach the repository config.
	ws.Cfg.VM.GPUs = []string{"0000:01:00.0"}
	ws.applyOverride()
	assert.Empty(t, ws.Cfg.VM.GPUs)
}

func TestReplaceBusySSHPort(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.File), []byte("name: proj\n"), 0o644))
	t.Chdir(dir)
	ws, err := loadWorkspace("")
	require.NoError(t, err)

	// Nothing stored yet: nothing to replace.
	require.NoError(t, ws.replaceBusySSHPort())
	stored, err := ws.Paths.StoredSSHPort()
	require.NoError(t, err)
	assert.Zero(t, stored)

	port, err := ws.sshPort()
	require.NoError(t, err)
	require.NoError(t, ws.replaceBusySSHPort(), "a free port is kept")
	stored, err = ws.Paths.StoredSSHPort()
	require.NoError(t, err)
	assert.Equal(t, port, stored)

	// Another program takes the stored port while the VM is stopped.
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err)
	defer func() {
		_ = listener.Close() // Test cleanup only.
	}()
	require.NoError(t, ws.replaceBusySSHPort())
	replaced, err := ws.Paths.StoredSSHPort()
	require.NoError(t, err)
	assert.NotEqual(t, port, replaced)
	again, err := ws.sshPort()
	require.NoError(t, err)
	assert.Equal(t, replaced, again)
	require.NoError(t, checkPortsFree(again, ws.sshPortHint(), nil))

	// A configured port is never replaced; the error says where it is set.
	ws.Cfg.SSH.Port = port
	require.NoError(t, ws.replaceBusySSHPort())
	err = checkPortsFree(port, ws.sshPortHint(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), config.File)
	assert.Contains(t, err.Error(), "kastl config edit")

	ws.Override = &config.Override{}
	ws.Override.SSH.Port = port
	err = checkPortsFree(port, ws.sshPortHint(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "local override "+ws.OverridePath)
	assert.NotContains(t, err.Error(), config.File)

	// An automatic port taken in a race: start again allocates another one.
	ws.Cfg.SSH.Port = 0
	err = checkPortsFree(port, ws.sshPortHint(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "start again")
}

func TestIsTerminal(t *testing.T) {
	null, err := os.Open(os.DevNull)
	require.NoError(t, err)
	t.Cleanup(func() { _ = null.Close() })
	assert.False(t, isTerminal(null), "a character device, but no terminal: `kastl start </dev/null`")

	regular, err := os.Create(filepath.Join(t.TempDir(), "file"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = regular.Close() })
	assert.False(t, isTerminal(regular))

	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})
	assert.False(t, isTerminal(reader))

	pty, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no pseudo terminal: %v", err)
	}
	t.Cleanup(func() { _ = pty.Close() })
	assert.True(t, isTerminal(pty))
}
