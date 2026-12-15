package main

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/gitsync"
	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/tui"
)

// newBranchRepo returns a host repository on main with vm/main fetched, and a git runner.
func newBranchRepo(t *testing.T) (string, func(args ...string)) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}
	run("init", "-q", "-b", "main")
	run("commit", "-q", "--allow-empty", "-m", "initial")
	run("update-ref", gitsync.RemoteRef("main"), "HEAD")
	return dir, run
}

func TestOtherBranchesCache(t *testing.T) {
	ctx := context.Background()
	dir, run := newBranchRepo(t)
	repo := gitsync.Repo{Dir: dir}
	cache := newOtherBranchesCache()

	others, _ := cache.get(ctx, repo, "main")
	assert.Empty(t, others)

	// A fetched VM branch changes the fingerprint: computed again.
	run("commit", "-q", "--allow-empty", "-m", "vm")
	run("update-ref", gitsync.RemoteRef("dev"), "HEAD")
	run("reset", "-q", "--hard", "HEAD~1")
	others, _ = cache.get(ctx, repo, "main")
	assert.Equal(t, []tui.BranchCommits{{Branch: "dev", Commits: 1}}, others)

	// Unchanged refs: served from the cache, even if the result would differ now (the
	// entry is replaced to prove it is used).
	cache.entries[dir] = otherBranchesEntry{current: "main", fingerprint: cache.entries[dir].fingerprint,
		others: []tui.BranchCommits{{Branch: "cached"}}}
	others, _ = cache.get(ctx, repo, "main")
	assert.Equal(t, "cached", others[0].Branch)

	// Another current branch or a moved host branch: computed again.
	others, _ = cache.get(ctx, repo, "other")
	assert.Equal(t, "dev", others[0].Branch)
	cache.entries[dir] = otherBranchesEntry{current: "main", fingerprint: cache.entries[dir].fingerprint,
		others: []tui.BranchCommits{{Branch: "cached"}}}
	run("commit", "-q", "--allow-empty", "-m", "host")
	others, _ = cache.get(ctx, repo, "main")
	assert.Equal(t, []tui.BranchCommits{{Branch: "dev", Commits: 1, Diverged: true}}, others)

	// Errors are not cached.
	broken := gitsync.Repo{Dir: t.TempDir()}
	others, _ = cache.get(ctx, broken, "main")
	assert.Empty(t, others)
	assert.NotContains(t, cache.entries, broken.Dir)

	var none *otherBranchesCache
	others, _ = none.get(ctx, repo, "main")
	assert.Len(t, others, 1, "a nil cache computes")
}

func TestUIBackendReviewBranch(t *testing.T) {
	dir, run := newBranchRepo(t)
	run("commit", "-q", "--allow-empty", "-m", "vm work")
	run("update-ref", gitsync.RemoteRef("dev"), "HEAD")
	run("update-ref", gitsync.RemoteRef("feature"), "HEAD")
	run("reset", "-q", "--hard", "HEAD~1")
	run("branch", "feature")
	vm := inventory.VM{Name: "proj", Workspace: dir}

	plan, err := uiBackend{}.Review(vm, "")
	require.NoError(t, err)
	assert.Contains(t, plan.Title, "main ← vm/dev", "the default after the fetch")
	require.NotNil(t, plan.Merge)
	assert.Equal(t, "dev", plan.Branch)
	assert.Equal(t, "main", plan.Into)

	plan, err = uiBackend{}.Review(vm, "dev")
	require.NoError(t, err)
	assert.Contains(t, plan.Title, "main ← vm/dev")

	_, err = uiBackend{}.Review(vm, "feature")
	require.Error(t, err, "never into another host branch than its own")
	assert.Contains(t, err.Error(), "the host has a branch feature now")

	_, err = uiBackend{}.Review(vm, "gone")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "vm/gone not found")
}

func TestOtherBranchesCacheForgetsUnusedProjects(t *testing.T) {
	ctx := context.Background()
	dir, _ := newBranchRepo(t)
	cache := newOtherBranchesCache()
	cache.entries["/gone"] = otherBranchesEntry{usedAt: time.Now().Add(-hostStatusForget)}
	cache.entries["/recent"] = otherBranchesEntry{usedAt: time.Now()}
	cache.get(ctx, gitsync.Repo{Dir: dir}, "main")
	assert.NotContains(t, cache.entries, "/gone")
	assert.Contains(t, cache.entries, "/recent")
	assert.Contains(t, cache.entries, dir)
}
