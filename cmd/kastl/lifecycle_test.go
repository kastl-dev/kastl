package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/agentclient"
	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/gitsync"
	"github.com/kastl-dev/kastl/internal/state"
)

// gitT runs git in dir with a fixed identity and fails the test on error.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func TestVMOnlyCommits(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.File), []byte("name: proj\n"), 0o644))
	gitT(t, dir, "init", "-q", "-b", "main")
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-q", "-m", "initial")

	// VM state as fetched: main has two unmerged commits, merged is fully on the host,
	// and feature exists only in the VM.
	gitT(t, dir, "checkout", "-q", "-b", "vmwork")
	gitT(t, dir, "commit", "-q", "--allow-empty", "-m", "vm 1")
	gitT(t, dir, "commit", "-q", "--allow-empty", "-m", "vm 2")
	gitT(t, dir, "update-ref", gitsync.RemoteRef("main"), "vmwork")
	gitT(t, dir, "update-ref", gitsync.RemoteRef("feature"), "vmwork~1")
	gitT(t, dir, "checkout", "-q", "main")
	gitT(t, dir, "branch", "-q", "-D", "vmwork")
	gitT(t, dir, "branch", "-q", "merged")
	gitT(t, dir, "update-ref", gitsync.RemoteRef("merged"), "main")
	t.Chdir(dir)

	ws, err := loadWorkspace("")
	require.NoError(t, err)
	repo, fetched, err := ws.fetchFromVM(context.Background())
	require.NoError(t, err, "a stopped VM has nothing to fetch")
	assert.False(t, fetched)
	branches, commits, err := vmOnlyBranches(context.Background(), repo)
	require.NoError(t, err)
	assert.Equal(t, []string{"feature", "main"}, branches, "only branches with commits missing on the host")
	assert.Equal(t, 3, commits)

	// Not knowing must never read as "nothing to save": no repository is an error ...
	_, _, err = vmOnlyBranches(context.Background(), gitsync.Repo{Dir: t.TempDir()})
	require.Error(t, err)
	assert.False(t, gitsync.Repo{Dir: t.TempDir()}.InWorkTree(context.Background()))
	assert.True(t, repo.InWorkTree(context.Background()))
	// ... as is a cancelled check (the timeout of a destroy phase).
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = vmOnlyBranches(cancelled, repo)
	require.Error(t, err)

	// What destroy does with them before the vm remote (and the vm/* refs) is removed.
	ref, err := repo.Backup(context.Background(), "main", "stamp")
	require.NoError(t, err)
	assert.Equal(t, gitT(t, dir, "rev-parse", gitsync.RemoteRef("main")), gitT(t, dir, "rev-parse", ref))
}

func TestSavedUnfetchedBranches(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.File), []byte("name: proj\n"), 0o644))
	gitT(t, dir, "init", "-q", "-b", "main")
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-q", "-m", "initial")
	head := gitT(t, dir, "rev-parse", "HEAD")
	gitT(t, dir, "update-ref", gitsync.RemoteRef("main"), head)
	t.Chdir(dir)

	ws, err := loadWorkspace("")
	require.NoError(t, err)
	require.NoError(t, ws.Paths.Ensure())
	repo := gitsync.Repo{Dir: ws.Dir}
	later := strings.Repeat("a", 40)

	tests := []struct {
		name          string
		status        *agentclient.RepoStatus
		atStop        bool
		wantSaved     bool
		wantUnfetched []string
	}{
		{name: "nothing saved"},
		{name: "all fetched", status: &agentclient.RepoStatus{Available: true, Heads: map[string]string{"main": head}}, wantSaved: true},
		{
			name:          "commits after the fetch",
			status:        &agentclient.RepoStatus{Available: true, Heads: map[string]string{"main": later, "new": head}},
			wantSaved:     true,
			wantUnfetched: []string{"main", "new"},
		},
		{name: "not saved at the stop", status: &agentclient.RepoStatus{Available: true, Heads: map[string]string{"main": later}}, atStop: true},
		{name: "saved at the stop", status: &agentclient.RepoStatus{Available: true, AtStop: true, Heads: map[string]string{"main": later}}, atStop: true, wantSaved: true, wantUnfetched: []string{"main"}},
		{name: "no repository", status: &agentclient.RepoStatus{}},
		{name: "invalid status", status: &agentclient.RepoStatus{Available: true, Heads: map[string]string{"main": "not a hash"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, os.RemoveAll(ws.Paths.RepoStatusFile()))
			if tt.status != nil {
				require.NoError(t, state.WriteJSON(ws.Paths.RepoStatusFile(), tt.status))
			}
			unfetched, saved := ws.savedUnfetchedBranches(context.Background(), repo, tt.atStop)
			assert.Equal(t, tt.wantSaved, saved)
			assert.Equal(t, tt.wantUnfetched, unfetched)
		})
	}
}

func TestDisplayRefs(t *testing.T) {
	assert.Empty(t, displayRefs(nil))
	assert.Equal(t, "vm/main, vm/fe␛ture", displayRefs([]string{"main", "fe\x1bture"}))
}
