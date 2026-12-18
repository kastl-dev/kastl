package gitsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// localGuest runs scripts in a local directory standing in for the guest home.
type localGuest struct {
	home string
}

// Run implements Guest.
func (g localGuest) Run(ctx context.Context, script string) (string, error) {
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	cmd.Dir = g.home
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	return out.String(), err
}

// ensureGuestRepo prepares the guest repository and returns its path and whether it was created.
func ensureGuestRepo(ctx context.Context, guest Guest, repoName, branch string) (string, bool, error) {
	repo, err := PrepareGuestRepo(ctx, guest, repoName, branch)
	return repo.Path, repo.Created, err
}

// gitIn runs git in dir and fails the test on error.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return string(bytes.TrimSpace(out))
}

// newHostRepo creates a host repository with one commit on branch main.
func newHostRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "my project")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	gitIn(t, dir, "init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README"), []byte("hello\n"), 0o644))
	gitIn(t, dir, "add", "README")
	gitIn(t, dir, "commit", "-q", "-m", "initial")
	return dir
}

func TestRepoName(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{input: "/home/u/kastl", want: "kastl"},
		{input: "/home/u/my project/", want: "my_project"},
		{input: "/", want: "repo"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			assert.Equal(t, tt.want, RepoName(tt.input))
		})
	}
}

func TestSyncRoundTrip(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}
	repoName := RepoName(hostDir)

	// First run creates the guest repository.
	guestPath, created, err := ensureGuestRepo(ctx, guest, repoName, "main")
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, filepath.Join(guest.home, "src", "my_project"), guestPath)

	// Second run is idempotent.
	_, created, err = ensureGuestRepo(ctx, guest, repoName, "main")
	require.NoError(t, err)
	assert.False(t, created)

	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.EnsureRemote(ctx), "ensure remote must be idempotent")

	// Push checks out the files in the guest working tree.
	require.NoError(t, repo.Push(ctx, nil))
	data, err := os.ReadFile(filepath.Join(guestPath, "README"))
	require.NoError(t, err)
	assert.Equal(t, "hello\n", string(data))

	// A commit made in the guest is fetched to the host.
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "NEW"), []byte("vm\n"), 0o644))
	gitIn(t, guestPath, "add", "NEW")
	gitIn(t, guestPath, "commit", "-q", "-m", "from vm")

	require.NoError(t, repo.Fetch(ctx))
	incoming, err := repo.Incoming(ctx, "main")
	require.NoError(t, err)
	require.Len(t, incoming, 1)
	assert.Contains(t, incoming[0], "from vm")

	// Unknown branch in the VM yields no commits.
	incoming, err = repo.Incoming(ctx, "nope")
	require.NoError(t, err)
	assert.Empty(t, incoming)
}

func TestPushRejectedOnDirtyGuest(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}

	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))

	// Uncommitted guest changes must never be overwritten.
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "README"), []byte("dirty\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(hostDir, "README"), []byte("host\n"), 0o644))
	gitIn(t, hostDir, "commit", "-q", "-am", "host change")

	assert.Error(t, repo.Push(ctx, nil))
	data, err := os.ReadFile(filepath.Join(guestPath, "README"))
	require.NoError(t, err)
	assert.Equal(t, "dirty\n", string(data))
}

func TestEnsureRemoteForeign(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	gitIn(t, hostDir, "remote", "add", RemoteName, "git@example.com:foo.git")

	repo := Repo{Dir: hostDir, RemoteURL: "kastl-x:src/x"}
	err := repo.EnsureRemote(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
}

func TestEnsureRemoteUpdatesKastlURL(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	gitIn(t, hostDir, "remote", "add", RemoteName, "kastl-old:src/x")

	repo := Repo{Dir: hostDir, RemoteURL: "kastl-new:src/x"}
	require.NoError(t, repo.EnsureRemote(ctx))
	assert.Equal(t, "kastl-new:src/x", gitIn(t, hostDir, "remote", "get-url", RemoteName))
}

func TestCurrentBranchDetached(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	gitIn(t, hostDir, "checkout", "-q", "--detach")

	_, err := Repo{Dir: hostDir}.CurrentBranch(ctx)
	assert.Error(t, err)
}

func TestGitMissing(t *testing.T) {
	guest := localGuest{home: t.TempDir()}
	t.Setenv("PATH", t.TempDir()) // No git and no other tools.

	_, _, err := ensureGuestRepo(context.Background(), guest, "x", "main")
	require.Error(t, err)
	assert.True(t, IsGitMissing(err), "unexpected error: %v", err)
}

func TestEnsureRemoteIsQuiet(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)

	var output bytes.Buffer
	repo := Repo{Dir: hostDir, RemoteURL: "kastl-x:src/x", Output: &output}
	require.NoError(t, repo.EnsureRemote(ctx))
	assert.Empty(t, output.String(), "probing for the missing remote must not print git errors")
}

func TestIdentity(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	gitIn(t, hostDir, "config", "user.name", "Jane O'Kastl")
	gitIn(t, hostDir, "config", "user.email", "jane@example.com")

	id := Repo{Dir: hostDir}.Identity(ctx)
	assert.Equal(t, Identity{Name: "Jane O'Kastl", Email: "jane@example.com"}, id)

	guest := localGuest{home: t.TempDir()}
	guestPath, _, err := ensureGuestRepo(ctx, guest, "proj", "main")
	require.NoError(t, err)
	require.NoError(t, SetGuestIdentity(ctx, guest, guestPath, id))
	assert.Equal(t, "Jane O'Kastl", gitIn(t, guestPath, "config", "user.name"))
	assert.Equal(t, "jane@example.com", gitIn(t, guestPath, "config", "user.email"))

	// Empty identity is a no-op.
	require.NoError(t, SetGuestIdentity(ctx, guest, guestPath, Identity{}))
}

func TestLFSLocksVerifyKey(t *testing.T) {
	tests := []struct {
		url  string
		want string
	}{
		{url: "kastl-proj:src/proj", want: "lfs.https://kastl-proj/src/proj.git/info/lfs.locksverify"},
		{url: "kastl-proj:/home/dev/src/proj.git", want: "lfs.https://kastl-proj/home/dev/src/proj.git/info/lfs.locksverify"},
		{url: "/local/path", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			assert.Equal(t, tt.want, lfsLocksVerifyKey(tt.url))
		})
	}

	ctx := context.Background()
	hostDir := newHostRepo(t)
	repo := Repo{Dir: hostDir, RemoteURL: "kastl-proj:src/proj"}
	require.NoError(t, repo.EnsureRemote(ctx))
	assert.Equal(t, "false", gitIn(t, hostDir, "config", "lfs.https://kastl-proj/src/proj.git/info/lfs.locksverify"))
}

func TestPushUploadsLFSAfterRecreate(t *testing.T) {
	_, err := exec.LookPath("git-lfs")
	if err != nil {
		t.Skip("git-lfs not installed")
	}
	ctx := context.Background()
	hostDir := newHostRepo(t)
	gitIn(t, hostDir, "lfs", "install", "--local")
	gitIn(t, hostDir, "lfs", "track", "*.bin")
	content := bytes.Repeat([]byte("lfs data "), 2000)
	require.NoError(t, os.WriteFile(filepath.Join(hostDir, "big.bin"), content, 0o644))
	gitIn(t, hostDir, "add", ".")
	gitIn(t, hostDir, "commit", "-q", "-m", "lfs")

	guest := localGuest{home: t.TempDir()}
	guestRepo, err := PrepareGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	require.True(t, guestRepo.LFS)

	repo := Repo{Dir: hostDir, RemoteURL: guestRepo.Path}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))
	require.NoError(t, repo.Fetch(ctx)) // vm/main now claims the VM has the objects.

	// Recreate the VM repository (kastl push --force): the tracking ref is stale now.
	require.NoError(t, os.RemoveAll(guestRepo.Path))
	_, err = PrepareGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	require.NoError(t, repo.Push(ctx, nil), "LFS objects must be uploaded despite the stale vm/main")

	data, err := os.ReadFile(filepath.Join(guestRepo.Path, "big.bin"))
	require.NoError(t, err)
	assert.Equal(t, content, data, "VM checkout contains the real file")
}

func TestPrepareCleansInterruptedFirstCopy(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}

	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	// Leftover of an interrupted checkout: a file that the first push will create.
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "README"), []byte("partial\n"), 0o644))

	_, _, err = ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)

	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil), "leftovers in a repository without commits must not block the first copy")

	data, err := os.ReadFile(filepath.Join(guestPath, "README"))
	require.NoError(t, err)
	assert.Equal(t, "hello\n", string(data))
}

func TestPrepareKeepsFilesOnceCopied(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}

	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))

	// Untracked work in the VM after the first copy must never be removed.
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "notes.txt"), []byte("mine\n"), 0o644))
	_, _, err = ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(guestPath, "notes.txt"))
}

// TestPrepareCleansFirstCopyLeftovers checks the cleanup of an interrupted first copy.
// Mount points are skipped by device (find -xdev), which needs a real mount: the e2e step
// pushForce covers them, including a name the mount table escapes.
func TestPrepareCleansFirstCopyLeftovers(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	guest := localGuest{home: home}
	guestPath := filepath.Join(home, GuestRelPath("proj"))

	require.NoError(t, os.MkdirAll(filepath.Join(guestPath, "out dir", "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "out dir", "sub", "x"), []byte("partial\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "leftover"), []byte("partial\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "-n"), []byte("partial\n"), 0o644))

	_, err := guest.Run(ctx, prepareGuestRepoScript("proj", "main"))
	require.NoError(t, err)
	entries, err := os.ReadDir(guestPath)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	assert.Equal(t, []string{".git"}, names, "leftovers are removed, the repository stays")
	assert.DirExists(t, filepath.Join(guestPath, ".git", "objects"))
}

func TestPrepareScriptSkipsOtherFilesystems(t *testing.T) {
	script := prepareGuestRepoScript("proj", "main")
	assert.NotContains(t, script, "git -C 'src/proj' clean", "exclude patterns cannot match escaped mount names")
	assert.Equal(t, 2, strings.Count(script, "find . -xdev"))
}

func TestPrepareKeepsFilesWithUnbornHead(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}

	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))

	// HEAD points to a branch without commits, but the repository has commits.
	gitIn(t, guestPath, "symbolic-ref", "HEAD", "refs/heads/other")
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "notes.txt"), []byte("mine\n"), 0o644))
	_, _, err = ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(guestPath, "notes.txt"))
}

func TestGitNeutralizesRemoteOutput(t *testing.T) {
	tests := []struct {
		name string
		// stderr is what the fake ssh prints (printf format), standing in for the VM.
		stderr string
	}{
		{name: "complete lines", stderr: `remote: \033]52;c;eA==\007clip\nremote: \033[2Jclear\n`},
		{name: "partial last line", stderr: `remote: \033]52;c;eA==\007clip\nremote: \033[2Jclear`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			repo := Repo{
				Dir:       newHostRepo(t),
				RemoteURL: "kastl-x:src/repo",
				// git appends host and command; false ignores them and fails the fetch.
				Env:    []string{"GIT_SSH_COMMAND=printf '" + tt.stderr + "' >&2; false"},
				Output: &output,
			}
			require.NoError(t, repo.quiet().EnsureRemote(context.Background()))

			err := repo.Fetch(context.Background())
			require.Error(t, err)
			// The streamed output is not repeated in the error, but kept neutralized in it.
			assert.NotContains(t, err.Error(), "clip", "shown above already")
			var gitErr *GitError
			require.ErrorAs(t, err, &gitErr)
			assert.NotContains(t, gitErr.Stderr, "\x1b", "no escape sequence in the error")
			assert.NotContains(t, gitErr.Stderr, "\a")
			assert.Contains(t, gitErr.Stderr, "clip")
			assert.Contains(t, gitErr.Stderr, "\nremote: ", "line breaks are kept")
			repo.Output = nil
			err = repo.Fetch(context.Background())
			assert.Contains(t, err.Error(), "clip", "not streamed: quoted in the error")
			assert.NotContains(t, err.Error(), "\x1b")
			assert.NotContains(t, output.String(), "\x1b", "no escape sequence in the output")
			assert.NotContains(t, output.String(), "\a")
			assert.Contains(t, output.String(), "clear")
			assert.True(t, strings.HasSuffix(output.String(), "\n"), "the last line is flushed")
		})
	}
}

func TestPrepareAddsNoPushOrigin(t *testing.T) {
	ctx := context.Background()

	// origin points to the remote helper, also in an existing repository.
	guest := localGuest{home: t.TempDir()}
	var path string
	var err error
	for range 2 { // Idempotent on every start.
		path, _, err = ensureGuestRepo(ctx, guest, "proj", "main")
		require.NoError(t, err)
		assert.Equal(t, "origin", gitIn(t, path, "remote"))
		assert.Equal(t, GuestOriginURL, gitIn(t, path, "remote", "get-url", "origin"))
		assert.Equal(t, "current", gitIn(t, path, "config", "push.default"))
	}

	// A remote set up in the VM is kept.
	other := localGuest{home: t.TempDir()}
	path, _, err = ensureGuestRepo(ctx, other, "proj", "main")
	require.NoError(t, err)
	gitIn(t, path, "remote", "set-url", "origin", "https://example.com/proj.git")
	_, _, err = ensureGuestRepo(ctx, other, "proj", "main")
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/proj.git", gitIn(t, path, "remote", "get-url", "origin"))
}

func TestCopyableBranch(t *testing.T) {
	ctx := context.Background()

	t.Run("branch with commit", func(t *testing.T) {
		dir := newHostRepo(t)
		branch, err := Repo{Dir: dir}.CopyableBranch(ctx)
		require.NoError(t, err)
		assert.Equal(t, "main", branch)
	})

	t.Run("subfolder of a repository", func(t *testing.T) {
		dir := filepath.Join(newHostRepo(t), "sub")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		branch, err := Repo{Dir: dir}.CopyableBranch(ctx)
		require.NoError(t, err)
		assert.Equal(t, "main", branch)
	})

	t.Run("no repository", func(t *testing.T) {
		dir := t.TempDir()
		_, err := Repo{Dir: dir}.CopyableBranch(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is not in a git repository")
		assert.Contains(t, err.Error(), "git init")
	})

	t.Run("no commits", func(t *testing.T) {
		dir := t.TempDir()
		gitIn(t, dir, "init", "-q", "-b", "main")
		_, err := Repo{Dir: dir}.CopyableBranch(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "branch main has no commits yet")
	})

	t.Run("detached HEAD", func(t *testing.T) {
		dir := newHostRepo(t)
		gitIn(t, dir, "checkout", "-q", "--detach")
		_, err := Repo{Dir: dir}.CopyableBranch(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "HEAD is detached")
	})

	t.Run("bare repository", func(t *testing.T) {
		dir := t.TempDir()
		gitIn(t, dir, "init", "-q", "--bare")
		_, err := Repo{Dir: dir}.CopyableBranch(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is not in a git repository")
	})
}

// lfsObjectPath returns where git-lfs stores content in the repository at dir.
func lfsObjectPath(dir string, content []byte) string {
	sum := sha256.Sum256(content)
	oid := hex.EncodeToString(sum[:])
	return filepath.Join(dir, ".git", "lfs", "objects", oid[0:2], oid[2:4], oid)
}

// newLFSSync returns a host repository tracking *.bin with LFS, pushed to a local guest
// repository, and the guest repository's path. Skips the test without git-lfs.
func newLFSSync(t *testing.T, hostFiles map[string][][]byte) (Repo, string) {
	t.Helper()
	_, err := exec.LookPath("git-lfs")
	if err != nil {
		t.Skip("git-lfs not installed")
	}
	ctx := context.Background()
	hostDir := newHostRepo(t)
	gitIn(t, hostDir, "lfs", "install", "--local")
	gitIn(t, hostDir, "lfs", "track", "*.bin")
	gitIn(t, hostDir, "add", ".gitattributes")
	gitIn(t, hostDir, "commit", "-q", "-m", "track")
	for name, versions := range hostFiles {
		commitVersions(t, hostDir, name, versions...)
	}

	guest := localGuest{home: t.TempDir()}
	guestRepo, err := PrepareGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	require.True(t, guestRepo.LFS)
	repo := Repo{Dir: hostDir, RemoteURL: guestRepo.Path}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))
	return repo, guestRepo.Path
}

// commitVersions commits each version of the file name in dir, one commit per version.
func commitVersions(t *testing.T, dir, name string, versions ...[]byte) {
	t.Helper()
	for i, content := range versions {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), content, 0o644))
		gitIn(t, dir, "add", name)
		gitIn(t, dir, "commit", "-q", "-m", fmt.Sprintf("%s version %d", name, i+1))
	}
}

func TestFetchDownloadsLFSOfIntermediateCommits(t *testing.T) {
	repo, guestPath := newLFSSync(t, nil)
	first := bytes.Repeat([]byte("first "), 100)
	second := bytes.Repeat([]byte("second "), 100)
	third := bytes.Repeat([]byte("third "), 100)
	commitVersions(t, guestPath, "x.bin", first, second)
	gitIn(t, guestPath, "checkout", "-q", "-b", "side")
	commitVersions(t, guestPath, "y.bin", third, []byte("tip of side\n"))
	gitIn(t, guestPath, "checkout", "-q", "main")

	require.NoError(t, repo.Fetch(context.Background()))
	for _, content := range [][]byte{first, second, third} {
		assert.FileExists(t, lfsObjectPath(repo.Dir, content), "objects of commits below the branch tips are fetched")
	}
}

func TestFetchSkipsLFSOfOldHistory(t *testing.T) {
	old := bytes.Repeat([]byte("old "), 100)
	repo, guestPath := newLFSSync(t, map[string][][]byte{"old.bin": {old, []byte("current\n")}})
	// Like a clone: neither side has the objects of old commits.
	require.NoError(t, os.Remove(lfsObjectPath(repo.Dir, old)))
	require.NoError(t, os.Remove(lfsObjectPath(guestPath, old)))
	added := bytes.Repeat([]byte("new "), 100)
	commitVersions(t, guestPath, "x.bin", added)

	require.NoError(t, repo.Fetch(context.Background()), "objects of old commits missing in the VM are not requested")
	assert.FileExists(t, lfsObjectPath(repo.Dir, added))
	assert.NoFileExists(t, lfsObjectPath(repo.Dir, old))
}

func TestFetchFailsOnMissingLFSObject(t *testing.T) {
	repo, guestPath := newLFSSync(t, nil)
	lost := bytes.Repeat([]byte("lost "), 100)
	commitVersions(t, guestPath, "x.bin", lost, []byte("tip\n"))
	require.NoError(t, os.Remove(lfsObjectPath(guestPath, lost)))

	err := repo.Fetch(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetch LFS objects from vm")
}

func TestFetchLFSIgnoresCommitSigning(t *testing.T) {
	repo, guestPath := newLFSSync(t, nil)
	// The commit of the pointers must not be signed: that would run gpg (here: fail).
	gitIn(t, repo.Dir, "config", "commit.gpgSign", "true")
	gitIn(t, repo.Dir, "config", "gpg.program", "false")
	content := bytes.Repeat([]byte("signed? "), 100)
	commitVersions(t, guestPath, "x.bin", content)

	require.NoError(t, repo.Fetch(context.Background()))
	assert.FileExists(t, lfsObjectPath(repo.Dir, content))
}

func TestFetchLFSWithoutSmallFiles(t *testing.T) {
	repo, guestPath := newLFSSync(t, nil)
	// No branch has a file small enough to be a pointer: nothing to fetch, no error.
	gitIn(t, guestPath, "checkout", "-q", "--orphan", "large")
	gitIn(t, guestPath, "rm", "-q", "-r", "-f", ".")
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "large.txt"), bytes.Repeat([]byte("x"), 2*lfsPointerMaxSize), 0o644))
	gitIn(t, guestPath, "add", "large.txt")
	gitIn(t, guestPath, "commit", "-q", "-m", "large")
	gitIn(t, guestPath, "branch", "-q", "-D", "main")

	require.NoError(t, repo.Fetch(context.Background()))
	blobs, err := repo.lfsPointerCandidates(context.Background(), []string{RemoteRef("large")})
	require.NoError(t, err)
	assert.Empty(t, blobs)
}
