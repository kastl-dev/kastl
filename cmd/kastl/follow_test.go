package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/gitsync"
)

func TestSoleMergeBranch(t *testing.T) {
	ctx := context.Background()
	dir, run := newBranchRepo(t)
	repo := gitsync.Repo{Dir: dir}
	assert.Empty(t, soleMergeBranch(ctx, repo, "main"), "nothing new in the VM")

	// One VM branch the host has no branch for, based on main.
	run("commit", "-q", "--allow-empty", "-m", "vm work")
	run("update-ref", gitsync.RemoteRef("dev"), "HEAD")
	run("reset", "-q", "--hard", "HEAD~1")
	assert.Equal(t, "dev", soleMergeBranch(ctx, repo, "main"))
	assert.Equal(t, "dev", soleMergeBranch(ctx, repo, "gone"), "the VM never had the current branch")

	// Commits on vm/main come first: the plain merge takes them, as before.
	run("update-ref", gitsync.RemoteRef("main"), gitsync.RemoteRef("dev"))
	assert.Empty(t, soleMergeBranch(ctx, repo, "main"))
	run("update-ref", gitsync.RemoteRef("main"), "HEAD")

	// A second candidate: the user has to name the branch.
	run("update-ref", gitsync.RemoteRef("other"), gitsync.RemoteRef("dev"))
	assert.Empty(t, soleMergeBranch(ctx, repo, "main"))
	run("update-ref", "-d", gitsync.RemoteRef("other"))

	// A branch the host has belongs on that branch, never on the current one.
	run("branch", "dev")
	assert.Empty(t, soleMergeBranch(ctx, repo, "main"))
	run("branch", "-D", "dev")

	// Diverged: main cannot be fast-forwarded to it.
	run("commit", "-q", "--allow-empty", "-m", "host work")
	assert.Empty(t, soleMergeBranch(ctx, repo, "main"))

	assert.Empty(t, soleMergeBranch(ctx, gitsync.Repo{Dir: t.TempDir()}, "main"), "not a repository")
}

func TestSwitchTarget(t *testing.T) {
	ctx := context.Background()
	dir, run := newBranchRepo(t)
	run("branch", "dev")
	repo := gitsync.Repo{Dir: dir}

	tests := []struct {
		name     string
		branches []string
		force    bool
		want     string
		wantErr  string
	}{
		{name: "current branch", want: "main"},
		{name: "named branch", branches: []string{"dev"}, want: "dev"},
		{name: "several branches", branches: []string{"main", "dev"}, wantErr: "single branch"},
		{name: "not a branch", branches: []string{"HEAD~0"}, wantErr: "needs a branch of the host"},
		{name: "unknown branch", branches: []string{"gone"}, wantErr: "needs a branch of the host"},
		{name: "with force", force: true, wantErr: "cannot be combined with --force"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := switchTarget(ctx, repo, tt.branches, tt.force)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	_, err := switchTarget(ctx, gitsync.Repo{Dir: t.TempDir()}, nil, false)
	require.Error(t, err, "no current branch")
}

func TestGuestSwitchResult(t *testing.T) {
	tests := []struct {
		name, out string
		want      string
		wantErr   string
	}{
		{name: "switched", out: "switched\nfeature\n", want: "The VM switched from feature to main (feature is kept in the VM)."},
		{name: "on the branch", out: "current\nmain\n", want: "The VM has main checked out."},
		{name: "dirty", out: "dirty\nfeature\n", wantErr: "not switched: it has uncommitted changes on feature"},
		{name: "unmerged", out: "unmerged\nfeature\n", wantErr: "its branch feature has commits that main lacks"},
		{name: "detached", out: "detached\n", wantErr: "it has no branch checked out"},
		{name: "nothing", out: "", wantErr: "did not tell whether it switched to main"},
		{name: "something else", out: "switched!\nfeature\n", wantErr: "did not tell whether it switched to main"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := guestSwitchResult(tt.out, "main")
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Contains(t, err.Error(), "pushed, but", "the push itself succeeded")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	// The branch name comes from the VM.
	message, err := guestSwitchResult("switched\nx\x1b]52;c;AAAA\x07\n", "main")
	require.NoError(t, err)
	assert.NotContains(t, message, "\x1b")
	_, err = guestSwitchResult("dirty\nx\x1b[2J\n", "main")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "\x1b")
}

// The script runs with a real git in a stand-in for the guest home.
func TestSwitchGuestScript(t *testing.T) {
	// newGuest returns a guest home with the repository proj: main with the commit of
	// feature merged (as after a push), feature checked out.
	newGuest := func(t *testing.T) (string, string) {
		t.Helper()
		home := t.TempDir()
		dir := filepath.Join(home, "proj")
		require.NoError(t, os.Mkdir(dir, 0o755))
		gitT(t, dir, "init", "-q", "-b", "main")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "file"), []byte("one\n"), 0o644))
		gitT(t, dir, "add", ".")
		gitT(t, dir, "commit", "-q", "-m", "initial")
		gitT(t, dir, "switch", "-q", "-c", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "file"), []byte("two\n"), 0o644))
		gitT(t, dir, "commit", "-q", "-am", "work")
		gitT(t, dir, "branch", "-f", "main", "feature")
		return home, dir
	}
	runScript := func(t *testing.T, home, rel, branch string) (string, error) {
		t.Helper()
		cmd := exec.Command("sh", "-c", switchGuestScript(rel, branch))
		cmd.Dir = home
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.Output()
		return string(out), err
	}

	tests := []struct {
		name string
		// prepare changes the guest repository before the script runs.
		prepare    func(t *testing.T, dir string)
		want       string
		wantBranch string
	}{
		{name: "merged and clean", want: "switched\nfeature\n", wantBranch: "main"},
		{name: "on the branch already", prepare: func(t *testing.T, dir string) { gitT(t, dir, "switch", "-q", "main") },
			want: "current\nmain\n", wantBranch: "main"},
		{name: "changed file", prepare: func(t *testing.T, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "file"), []byte("three\n"), 0o644))
		}, want: "dirty\nfeature\n", wantBranch: "feature"},
		{name: "staged file", prepare: func(t *testing.T, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "file"), []byte("three\n"), 0o644))
			gitT(t, dir, "add", "file")
		}, want: "dirty\nfeature\n", wantBranch: "feature"},
		{name: "untracked file stays", prepare: func(t *testing.T, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "new"), []byte("new\n"), 0o644))
		}, want: "switched\nfeature\n", wantBranch: "main"},
		{name: "commit not in the target", prepare: func(t *testing.T, dir string) {
			gitT(t, dir, "commit", "-q", "--allow-empty", "-m", "more work")
		}, want: "unmerged\nfeature\n", wantBranch: "feature"},
		{name: "detached", prepare: func(t *testing.T, dir string) { gitT(t, dir, "switch", "-q", "--detach") },
			want: "detached\n", wantBranch: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home, dir := newGuest(t)
			if tt.prepare != nil {
				tt.prepare(t, dir)
			}
			feature := gitT(t, dir, "rev-parse", "refs/heads/feature")

			out, err := runScript(t, home, "proj", "main")
			require.NoError(t, err)
			assert.Equal(t, tt.want, out)
			assert.Equal(t, tt.wantBranch, gitT(t, dir, "branch", "--show-current"))
			assert.Equal(t, feature, gitT(t, dir, "rev-parse", "refs/heads/feature"), "the VM's branch is kept")

			if tt.want == "switched\nfeature\n" {
				// Again, as after a lost connection: nothing more to do.
				out, err = runScript(t, home, "proj", "main")
				require.NoError(t, err)
				assert.Equal(t, "current\nmain\n", out)
			}
		})
	}

	t.Run("no repository", func(t *testing.T) {
		_, err := runScript(t, t.TempDir(), "proj", "main")
		require.Error(t, err)
	})
	t.Run("no such branch", func(t *testing.T) {
		home, dir := newGuest(t)
		out, err := runScript(t, home, "proj", "gone")
		require.NoError(t, err)
		assert.Equal(t, "unmerged\nfeature\n", out, "nothing to switch to")
		assert.Equal(t, "feature", gitT(t, dir, "branch", "--show-current"))
	})
	t.Run("untracked file the target would overwrite", func(t *testing.T) {
		home, dir := newGuest(t)
		// main gets a file that feature lacks, feature stays an ancestor of it.
		gitT(t, dir, "switch", "-q", "main")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "new"), []byte("from main\n"), 0o644))
		gitT(t, dir, "add", "new")
		gitT(t, dir, "commit", "-q", "-m", "host work")
		gitT(t, dir, "switch", "-q", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "new"), []byte("from the VM\n"), 0o644))

		_, err := runScript(t, home, "proj", "main")
		require.Error(t, err, "git refuses the switch")
		assert.Equal(t, "feature", gitT(t, dir, "branch", "--show-current"))
		content, err := os.ReadFile(filepath.Join(dir, "new"))
		require.NoError(t, err)
		assert.Equal(t, "from the VM\n", string(content))
	})
	t.Run("names are quoted", func(t *testing.T) {
		home, dir := newGuest(t)
		require.NoError(t, os.Rename(dir, filepath.Join(home, "it's $(touch pwned)")))
		dir = filepath.Join(home, "it's $(touch pwned)")
		gitT(t, dir, "branch", "-m", "main", "ma;in")
		out, err := runScript(t, home, "it's $(touch pwned)", "ma;in")
		require.NoError(t, err)
		assert.Equal(t, "switched\nfeature\n", out)
		assert.NoFileExists(t, filepath.Join(home, "pwned"))
		assert.NoFileExists(t, filepath.Join(dir, "pwned"))
	})
}
