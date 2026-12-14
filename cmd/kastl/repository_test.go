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

	"github.com/kastl-dev/kastl/internal/gitsync"
)

func TestEmptyRepoScript(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, home, repo string)
		wantErr bool
	}{
		{
			name: "files, hidden files, nested directories and symlinks",
			setup: func(t *testing.T, home, repo string) {
				writeTestFile(t, filepath.Join(repo, "README.md"))
				writeTestFile(t, filepath.Join(repo, ".git", "objects", "ab", "cdef"))
				writeTestFile(t, filepath.Join(repo, "a", "b", "c", ".hidden"))
				require.NoError(t, os.MkdirAll(filepath.Join(repo, "empty", "dir"), 0o755))
				require.NoError(t, os.Symlink(filepath.Join(home, "outside.txt"), filepath.Join(repo, "link")))
				require.NoError(t, os.Symlink(home, filepath.Join(repo, "dirlink")))
			},
		},
		{
			name:  "missing repository",
			setup: func(t *testing.T, home, repo string) { require.NoError(t, os.Remove(repo)) },
		},
		{
			name: "file that cannot be removed",
			setup: func(t *testing.T, home, repo string) {
				locked := filepath.Join(repo, "locked")
				writeTestFile(t, filepath.Join(locked, "file"))
				require.NoError(t, os.Chmod(locked, 0o555))
				t.Cleanup(func() { _ = os.Chmod(locked, 0o755) }) // So TempDir can remove it.
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.wantErr && os.Getuid() == 0 {
				t.Skip("root can remove files in read-only directories")
			}
			home := t.TempDir()
			repo := filepath.Join(home, "src", "repo")
			require.NoError(t, os.MkdirAll(repo, 0o755))
			writeTestFile(t, filepath.Join(home, "outside.txt"))
			tt.setup(t, home, repo)

			cmd := exec.Command("sh", "-c", emptyRepoScript("src/repo"))
			cmd.Dir = home
			out, err := cmd.CombinedOutput()
			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, string(out), "cannot remove")
				return
			}
			require.NoError(t, err, "%s", out)

			entries, err := os.ReadDir(repo)
			if !os.IsNotExist(err) {
				require.NoError(t, err)
			}
			assert.Empty(t, entries)
			// Symlink targets outside the repository are untouched.
			assert.FileExists(t, filepath.Join(home, "outside.txt"))
		})
	}
}

// writeTestFile creates a file and its parent directories.
func writeTestFile(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o644))
}

func TestMergeInteractive(t *testing.T) {
	tests := []struct {
		name                          string
		interactive, plain, yes, term bool
		want                          bool
		wantErr                       bool
	}{
		{name: "terminal default", term: true, want: true},
		{name: "pipe default", term: false, want: false},
		{name: "plain in terminal", plain: true, term: true, want: false},
		{name: "yes in terminal", yes: true, term: true, want: false},
		{name: "explicit interactive", interactive: true, term: true, want: true},
		{name: "explicit interactive without terminal", interactive: true, want: true},
		{name: "interactive and plain", interactive: true, plain: true, term: true, wantErr: true},
		{name: "interactive and yes", interactive: true, yes: true, term: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mergeInteractive(tt.interactive, tt.plain, tt.yes, tt.term)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseGuestHeads(t *testing.T) {
	hash := strings.Repeat("a", 40)
	tests := []struct {
		name string
		out  string
		want map[string]string
	}{
		{name: "empty", out: "", want: map[string]string{}},
		{
			name: "branches",
			out:  hash + " main\n" + hash + " feature/x\n",
			want: map[string]string{"main": hash, "feature/x": hash},
		},
		{name: "malformed lines skipped", out: "garbage\n \n" + hash + " \n" + hash + " main\n", want: map[string]string{"main": hash}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, parseGuestHeads(tt.out))
		})
	}
}

func TestGuestRepoSnapshotEqual(t *testing.T) {
	base := guestRepoSnapshot{lost: []string{"commit on main: abc x"}, branches: []string{"main"}}
	tests := []struct {
		name  string
		other guestRepoSnapshot
		want  bool
	}{
		{name: "same", other: guestRepoSnapshot{lost: []string{"commit on main: abc x"}, branches: []string{"main"}}, want: true},
		{name: "new commit", other: guestRepoSnapshot{lost: []string{"commit on main: def y", "commit on main: abc x"}, branches: []string{"main"}}},
		{name: "new uncommitted file", other: guestRepoSnapshot{lost: []string{"commit on main: abc x", "uncommitted: ?? new"}, branches: []string{"main"}}},
		{name: "new branch", other: guestRepoSnapshot{lost: []string{"commit on main: abc x"}, branches: []string{"main", "other"}}},
		{name: "nothing left", other: guestRepoSnapshot{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, base.equal(tt.other))
		})
	}
}

func TestOtherBranchesHint(t *testing.T) {
	ctx := context.Background()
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
	repo := gitsync.Repo{Dir: dir}

	assert.Empty(t, otherBranchesHint(ctx, repo, "main"), "nothing new anywhere")

	// A VM branch the host does not have, and one it has.
	run("commit", "-q", "--allow-empty", "-m", "vm work")
	run("update-ref", gitsync.RemoteRef("dev"), "HEAD")
	run("branch", "feature", "HEAD~1")
	run("update-ref", gitsync.RemoteRef("feature"), "HEAD")
	run("reset", "-q", "--hard", "HEAD~1")

	hint := otherBranchesHint(ctx, repo, "main")
	assert.Contains(t, hint, "vm/dev, 1 commit(s). No host branch dev")
	assert.Contains(t, hint, "fast-forward main to it with 'kastl merge dev'")
	assert.Contains(t, hint, "vm/feature, 1 commit(s). Review with 'kastl log feature'; merge with 'git switch feature'")

	_, err := resolveVMBranch(ctx, repo, "gone")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "vm/gone not found; start the VM or run 'kastl fetch'\nOther VM branches")
}

func TestGuestBranchNote(t *testing.T) {
	assert.Empty(t, guestBranchNote("", []string{"main"}, false), "unknown or detached")
	assert.Empty(t, guestBranchNote("main", []string{"main"}, true))
	assert.Empty(t, guestBranchNote("dev", []string{"main", "dev"}, true))

	note := guestBranchNote("dev", []string{"main"}, true)
	assert.Contains(t, note, "the VM has branch dev checked out")
	assert.Contains(t, note, "'git switch main'")
	assert.Contains(t, note, "'kastl push dev'")

	note = guestBranchNote("dev", []string{"main"}, false)
	assert.Contains(t, note, "which the host does not have")
	assert.Contains(t, note, "'kastl merge dev'")
	assert.Contains(t, note, "'git switch main'")

	note = guestBranchNote("x\x1b]52;c;AAAA\x07", []string{"main"}, false)
	assert.NotContains(t, note, "\x1b", "the branch name comes from the VM")
}
