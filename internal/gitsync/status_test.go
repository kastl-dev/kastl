package gitsync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// guestHeads returns the branch heads of the guest repository, as the agent reports them.
func guestHeads(t *testing.T, dir string) map[string]string {
	t.Helper()
	heads := make(map[string]string)
	out := gitIn(t, dir, "for-each-ref", "--format=%(objectname) %(refname:lstrip=2)", "refs/heads/")
	for _, line := range strings.Split(out, "\n") {
		hash, name, ok := strings.Cut(line, " ")
		if ok {
			heads[name] = hash
		}
	}
	return heads
}

func TestUnfetchedBranches(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}

	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))

	// Right after the push everything is fetched.
	unfetched, err := repo.UnfetchedBranches(ctx, guestHeads(t, guestPath))
	require.NoError(t, err)
	assert.Empty(t, unfetched)

	// Work in the VM: a commit on main and a new branch.
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "a.txt"), []byte("a\n"), 0o644))
	gitIn(t, guestPath, "add", "a.txt")
	gitIn(t, guestPath, "commit", "-q", "-m", "vm work")
	gitIn(t, guestPath, "branch", "feature")

	heads := guestHeads(t, guestPath)
	unfetched, err = repo.UnfetchedBranches(ctx, heads)
	require.NoError(t, err)
	assert.Equal(t, []string{"feature", "main"}, unfetched)

	// A fetch clears the reminder.
	require.NoError(t, repo.Fetch(ctx))
	unfetched, err = repo.UnfetchedBranches(ctx, heads)
	require.NoError(t, err)
	assert.Empty(t, unfetched)
}

func TestUncommittedFiles(t *testing.T) {
	ctx := context.Background()
	dir := newHostRepo(t)
	repo := Repo{Dir: dir}

	count, err := repo.UncommittedFiles(ctx)
	require.NoError(t, err)
	assert.Zero(t, count, "fresh repository")

	// A changed file, a staged rename, an untracked file with a newline in its name and an
	// ignored file: the rename and the odd name count once each, the ignored file not.
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*.log\n"), 0o644))
	gitIn(t, dir, "add", ".gitignore")
	gitIn(t, dir, "commit", "-q", "-m", "ignore logs")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b\n"), 0o644))
	gitIn(t, dir, "add", "a.txt", "b.txt")
	gitIn(t, dir, "commit", "-q", "-m", "files")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("changed\n"), 0o644))
	gitIn(t, dir, "mv", "b.txt", "c.txt")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "new\nline.txt"), []byte("x\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "build.log"), []byte("x\n"), 0o644))

	count, err = repo.UncommittedFiles(ctx)
	require.NoError(t, err)
	assert.Equal(t, 3, count)
}

func TestUncommittedFilesOutsideRepository(t *testing.T) {
	_, err := Repo{Dir: t.TempDir()}.UncommittedFiles(context.Background())
	assert.ErrorContains(t, err, "read working tree status")
}

func TestBranchesWithUnfetchedCommits(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}

	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))
	before := guestHeads(t, guestPath)

	// A host commit pushed into the VM moves vm/main; a guest status cached before the
	// push still shows the old head.
	gitIn(t, hostDir, "commit", "-q", "--allow-empty", "-m", "host work")
	require.NoError(t, repo.Push(ctx, nil))
	unfetched, err := repo.BranchesWithUnfetchedCommits(ctx, before, "")
	require.NoError(t, err)
	assert.Empty(t, unfetched, "stale status after a push")
	exact, err := repo.UnfetchedBranches(ctx, before)
	require.NoError(t, err)
	assert.Equal(t, []string{"main"}, exact, "the exact check still sees the difference")

	// A branch the VM moved back has nothing new to fetch.
	gitIn(t, guestPath, "reset", "-q", "--hard", "HEAD~1")
	unfetched, err = repo.BranchesWithUnfetchedCommits(ctx, guestHeads(t, guestPath), "")
	require.NoError(t, err)
	assert.Empty(t, unfetched, "branch moved back")

	// New VM commits and branches never fetched are reported.
	gitIn(t, guestPath, "commit", "-q", "--allow-empty", "-m", "vm work")
	gitIn(t, guestPath, "branch", "feature")
	unfetched, err = repo.BranchesWithUnfetchedCommits(ctx, guestHeads(t, guestPath), "")
	require.NoError(t, err)
	assert.Equal(t, []string{"feature", "main"}, unfetched)
}

func TestBranchesWithUnfetchedCommitsRejectsInvalidHashes(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	repo := Repo{Dir: hostDir}
	head := gitIn(t, hostDir, "rev-parse", "HEAD")
	gitIn(t, hostDir, "update-ref", RemoteRef("main"), head)
	gitIn(t, hostDir, "commit", "-q", "--allow-empty", "-m", "later")
	gitIn(t, hostDir, "update-ref", RemoteRef("later"), "HEAD")

	// Hashes from the VM that are not full object names are never passed to git and
	// count as unfetched, even if git would resolve them to a fetched commit.
	output := filepath.Join(t.TempDir(), "out")
	unfetched, err := repo.BranchesWithUnfetchedCommits(ctx, map[string]string{
		"main":  "--output=" + output,
		"later": head[:12],
	}, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"later", "main"}, unfetched)
	assert.NoFileExists(t, output)
}

func TestBranchesWithUnfetchedCommitsNeverFetchesFromPromisor(t *testing.T) {
	ctx := context.Background()
	origin := newHostRepo(t)
	gitIn(t, origin, "config", "uploadpack.allowfilter", "true")
	hostDir := filepath.Join(t.TempDir(), "clone")
	gitIn(t, origin, "clone", "-q", "--filter=blob:none", "file://"+origin, hostDir)

	// Any contact with origin from now on leaves a marker.
	marker := filepath.Join(t.TempDir(), "contacted")
	script := filepath.Join(t.TempDir(), "upload-pack")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+marker+"'\nexec git-upload-pack \"$@\"\n"), 0o755))
	gitIn(t, hostDir, "config", "remote.origin.uploadpack", script)
	gitIn(t, hostDir, "update-ref", RemoteRef("main"), "HEAD")

	repo := Repo{Dir: hostDir}
	unknown := strings.Repeat("ab", 20)
	unfetched, err := repo.BranchesWithUnfetchedCommits(ctx, map[string]string{"main": unknown}, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"main"}, unfetched)
	assert.NoFileExists(t, marker, "a VM-chosen object name must not make the host fetch from origin")
}

func TestBranchesWithUnfetchedCommitsBoundsChecks(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	repo := Repo{Dir: hostDir}
	old := gitIn(t, hostDir, "rev-parse", "HEAD")
	gitIn(t, hostDir, "commit", "-q", "--allow-empty", "-m", "pushed")

	// Every branch has a stale head that is an ancestor of its vm/<branch>: only the first
	// maxAncestorChecks (sorted) are checked, the rest count as unfetched.
	heads := make(map[string]string)
	for i := range maxAncestorChecks + 3 {
		name := fmt.Sprintf("b%02d", i)
		gitIn(t, hostDir, "update-ref", RemoteRef(name), "HEAD")
		heads[name] = old
	}
	unfetched, err := repo.BranchesWithUnfetchedCommits(ctx, heads, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"b08", "b09", "b10"}, unfetched)
}

func TestBranchesWithUnfetchedCommitsChecksCurrentBranchFirst(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	repo := Repo{Dir: hostDir}
	old := gitIn(t, hostDir, "rev-parse", "HEAD")
	gitIn(t, hostDir, "commit", "-q", "--allow-empty", "-m", "pushed")

	// Branches that sort first would use up the checks; the current branch, a stale head
	// contained in its vm/<branch>, is checked first and counts as fetched. Invalid hashes
	// use up no checks.
	heads := map[string]string{"main": old}
	gitIn(t, hostDir, "update-ref", RemoteRef("main"), "HEAD")
	for i := range maxAncestorChecks + 3 {
		name := fmt.Sprintf("a%02d", i)
		gitIn(t, hostDir, "update-ref", RemoteRef(name), "HEAD")
		heads[name] = old
	}
	heads["0invalid"] = "not-a-hash"
	gitIn(t, hostDir, "update-ref", RemoteRef("0invalid"), "HEAD")

	unfetched, err := repo.BranchesWithUnfetchedCommits(ctx, heads, "main")
	require.NoError(t, err)
	assert.Equal(t, []string{"0invalid", "a07", "a08", "a09", "a10"}, unfetched)
}
