package gitsync

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSensitiveFiles(t *testing.T) {
	files := []string{
		"main.go",
		"internal/x/y.go",
		".kastl/config.yaml",
		".gitattributes",
		"Taskfile.yml",
		"third_party/Taskfile.yml",
		"sub/Makefile",
		"scripts/build.sh",
		"tools/gen.sh",
		".github/workflows/ci.yml",
		"go.mod",
		"go.sum",
		"README.md",
		"third_party/linux/x86_64.config",
		".envrc",
		"web/package.json",
	}
	assert.Equal(t, []string{
		".kastl/config.yaml",
		".gitattributes",
		"Taskfile.yml",
		"third_party/Taskfile.yml",
		"sub/Makefile",
		"scripts/build.sh",
		"tools/gen.sh",
		".github/workflows/ci.yml",
		"go.mod",
		"third_party/linux/x86_64.config",
		".envrc",
		"web/package.json",
	}, SensitiveFiles(files))
}

func TestIsSensitive(t *testing.T) {
	tests := []struct {
		file string
		want bool
	}{
		{file: "makefile", want: true},
		{file: "sub/GNUmakefile", want: true},
		{file: "MAKEFILE", want: true},
		{file: "taskfile.yml", want: true},
		{file: "Taskfile.yaml", want: true},
		{file: "sub/taskfile.dist.yml", want: true},
		{file: ".Kastl/config.yaml", want: true},
		{file: ".ENVRC", want: true},
		{file: "Scripts/x.py", want: true},
		{file: "ä/Makefile", want: true},
		{file: ".lfsconfig", want: true},
		{file: ".cargo/config.toml", want: true},
		{file: ".cargo/config", want: true},
		{file: "crates/x/.cargo/config.toml", want: true},
		{file: ".npmrc", want: true},
		{file: "web/.npmrc", want: true},
		{file: ".yarnrc", want: true},
		{file: ".yarnrc.yml", want: true},
		{file: ".yarn/releases/yarn.cjs", want: true},
		{file: "go.work", want: true},
		{file: "go.work.sum", want: true},
		{file: "sub/Cargo.toml", want: true},
		{file: "main.go", want: false},
		{file: "go.sum", want: false},
		{file: "docs/makefile.md", want: false},
		{file: "cargo/config", want: false},
		{file: "sub/.kastl/config.yaml", want: false},
		{file: "sub/scripts/x.py", want: false},
		{file: "x.cargo/config", want: false},
		{file: ".githooks/pre-commit", want: true},
		{file: "tools/.githooks/pre-push", want: true},
		{file: "sub/.github/workflows/x.yml", want: true},
		{file: ".husky/pre-commit", want: true},
		{file: ".husky", want: true},
		{file: "lefthook.yml", want: true},
		{file: "lefthook-local.yml", want: true},
		{file: ".lefthook.yml", want: true},
		{file: ".pre-commit-config.yaml", want: true},
		{file: "Justfile", want: true},
		{file: "web/justfile", want: true},
		{file: ".tool-versions", want: true},
		{file: "mise.toml", want: true},
		{file: ".mise.local.toml", want: true},
		{file: "rust-toolchain.toml", want: true},
		{file: "flake.nix", want: true},
		{file: "shell.nix", want: true},
		{file: ".kastl", want: true},
		{file: "scripts", want: true},
		{file: "third_party", want: true},
		{file: "docs/git.md", want: false},
		{file: "lefthook.md", want: false},
		{file: "scriptsx/a", want: false},
		{file: "frontend/.husky/pre-commit", want: true},
		{file: "web/.yarn/releases/yarn-4.1.cjs", want: true},
		{file: "sub/.config/mise/config.toml", want: true},
		{file: "sub/.mise/tasks/x", want: true},
		{file: "sub/.vscode/tasks.json", want: true},
		{file: "sub/.vscode", want: true},
		{file: "docs/my.vscode.md", want: false},
		{file: "pyproject.toml", want: true},
		{file: "py/setup.py", want: true},
		{file: "setup.cfg", want: true},
		{file: "tests/conftest.py", want: true},
		{file: "noxfile.py", want: true},
		{file: "tox.ini", want: true},
		{file: "CMakeLists.txt", want: true},
		{file: "cmake/FindFoo.cmake", want: true},
		{file: "sub/meson.build", want: true},
		{file: "meson.options", want: true},
		{file: "build.gradle", want: true},
		{file: "app/build.gradle.kts", want: true},
		{file: "settings.gradle.kts", want: true},
		{file: "gradlew", want: true},
		{file: "gradle/wrapper/gradle-wrapper.properties", want: true},
		{file: "android/gradle/wrapper/gradle-wrapper.jar", want: true},
		{file: "pom.xml", want: true},
		{file: "mvnw", want: true},
		{file: ".mvn/wrapper/maven-wrapper.properties", want: true},
		{file: "java/.mvn/jvm.config", want: true},
		{file: "Gemfile", want: true},
		{file: "Rakefile", want: true},
		{file: ".pnpmfile.cjs", want: true},
		{file: "deno.json", want: true},
		{file: "web/deno.jsonc", want: true},
		{file: "Dockerfile", want: true},
		{file: "services/api/Dockerfile", want: true},
		{file: "Dockerfile.kastl", want: true},
		{file: "api.dockerfile", want: true},
		{file: "sub/Containerfile", want: true},
		{file: "compose.yaml", want: true},
		{file: "compose.override.yml", want: true},
		{file: "deploy/docker-compose.yml", want: true},
		{file: "docker-compose.prod.yaml", want: true},
		{file: ".cargo/env", want: true},
		{file: "crates/x/build.rs", want: true},
		{file: "docs/docker.md", want: false},
		{file: "composer.yml", want: false},
		{file: "gradle.properties.md", want: false},
		{file: "src/setup.pyc", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			assert.Equal(t, tt.want, isSensitive(tt.file))
		})
	}
}

func TestChangedFilesSpecialPathsAndRenames(t *testing.T) {
	ctx := context.Background()
	dir := newHostRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".envrc"), []byte("export A=1\n"), 0o644))
	gitIn(t, dir, "add", ".envrc")
	gitIn(t, dir, "commit", "-q", "-m", "envrc")

	// VM side: move .envrc away and add a Makefile below a non-ASCII directory.
	gitIn(t, dir, "checkout", "-q", "-b", "vmwork")
	gitIn(t, dir, "mv", ".envrc", "envrc.txt")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "ä"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ä", "Makefile"), []byte("all:\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, " lead"), []byte("x\n"), 0o644))
	gitIn(t, dir, "add", "-A")
	// Renames are detected by default (diff.renames); the result must not depend on it.
	gitIn(t, dir, "config", "diff.renames", "copies")
	gitIn(t, dir, "commit", "-q", "-m", "vm change")
	gitIn(t, dir, "checkout", "-q", "main")

	repo := Repo{Dir: dir}
	files, err := repo.ChangedFiles(ctx, "vmwork")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{".envrc", "envrc.txt", "ä/Makefile", " lead"}, files)
	assert.ElementsMatch(t, []string{".envrc", "ä/Makefile"}, SensitiveFiles(files))

	_, err = repo.ChangedFiles(ctx, "no-such-branch")
	assert.Error(t, err)
}

func TestDivergence(t *testing.T) {
	ctx := context.Background()
	dir := newHostRepo(t)
	repo := Repo{Dir: dir}
	commit := func(msg string) {
		gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", msg)
	}

	// The VM has the initial commit plus two own commits.
	gitIn(t, dir, "checkout", "-q", "-b", "vmwork")
	commit("vm 1")
	commit("vm 2")
	gitIn(t, dir, "update-ref", RemoteRef("main"), "vmwork")
	gitIn(t, dir, "checkout", "-q", "main")
	gitIn(t, dir, "branch", "-q", "-D", "vmwork")

	tests := []struct {
		name         string
		hostCommits  int
		wantIncoming int
		wantOutgoing int
	}{
		{name: "only incoming", wantIncoming: 2},
		{name: "diverged", hostCommits: 1, wantIncoming: 2, wantOutgoing: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for i := 0; i < tt.hostCommits; i++ {
				commit("host")
			}
			incoming, outgoing, err := repo.Divergence(ctx, "main")
			require.NoError(t, err)
			assert.Equal(t, tt.wantIncoming, incoming)
			assert.Equal(t, tt.wantOutgoing, outgoing)
		})
	}

	_, _, err := repo.Divergence(ctx, "unknown")
	assert.Error(t, err, "vm/<branch> must exist")

	// The newest incoming commits first, limited on request.
	latest, err := repo.LatestIncomingCommits(ctx, RemoteRef("main"), 1)
	require.NoError(t, err)
	require.Len(t, latest, 1)
	assert.Regexp(t, `^[0-9a-f]+ vm 2$`, latest[0])
	all, err := repo.LatestIncomingCommits(ctx, RemoteRef("main"), 0)
	require.NoError(t, err)
	assert.Len(t, all, 2)
	_, err = repo.LatestIncomingCommits(ctx, RemoteRef("unknown"), 1)
	assert.Error(t, err)

	// Colors of the user's git config never end up in the list.
	gitIn(t, dir, "config", "color.ui", "always")
	latest, err = repo.LatestIncomingCommits(ctx, RemoteRef("main"), 1)
	require.NoError(t, err)
	require.Len(t, latest, 1)
	assert.NotContains(t, latest[0], "\x1b")
}

func TestReviewAndMerge(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}

	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))

	assert.False(t, repo.HasRemoteBranch(ctx, "nope"), "unknown branch")

	// Commit in the VM touching a normal and a sensitive file.
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "code.go"), []byte("package x\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "Taskfile.yml"), []byte("version: 3\n"), 0o644))
	gitIn(t, guestPath, "add", ".")
	gitIn(t, guestPath, "commit", "-q", "-m", "vm change")

	require.NoError(t, repo.Fetch(ctx))
	assert.True(t, repo.HasRemoteBranch(ctx, "main"))

	files, err := repo.ChangedFiles(ctx, RemoteRef("main"))
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"code.go", "Taskfile.yml"}, files)
	assert.Equal(t, []string{"Taskfile.yml"}, SensitiveFiles(files))

	require.NoError(t, mergeBranch(ctx, repo, "main"))
	assert.FileExists(t, filepath.Join(hostDir, "code.go"))

	files, err = repo.ChangedFiles(ctx, RemoteRef("main"))
	require.NoError(t, err)
	assert.Empty(t, files, "nothing left after merge")
}

func TestMergeFastForwardDiverged(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}

	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))

	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "vm.txt"), []byte("vm\n"), 0o644))
	gitIn(t, guestPath, "add", ".")
	gitIn(t, guestPath, "commit", "-q", "-m", "vm")
	require.NoError(t, os.WriteFile(filepath.Join(hostDir, "host.txt"), []byte("host\n"), 0o644))
	gitIn(t, hostDir, "add", ".")
	gitIn(t, hostDir, "commit", "-q", "-m", "host")

	require.NoError(t, repo.Fetch(ctx))
	err = mergeBranch(ctx, repo, "main")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "diverged")
	assert.NoFileExists(t, filepath.Join(hostDir, "vm.txt"), "nothing must be merged")
}

func TestOnlyInVM(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}

	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))

	// Commit on main and on a branch that only exists in the VM.
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "a.txt"), []byte("a\n"), 0o644))
	gitIn(t, guestPath, "add", ".")
	gitIn(t, guestPath, "commit", "-q", "-m", "vm on main")
	gitIn(t, guestPath, "checkout", "-q", "-b", "feature")
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "b.txt"), []byte("b\n"), 0o644))
	gitIn(t, guestPath, "add", ".")
	gitIn(t, guestPath, "commit", "-q", "-m", "vm feature")
	gitIn(t, guestPath, "checkout", "-q", "main")

	require.NoError(t, repo.Fetch(ctx))
	branches, err := repo.RemoteBranches(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"main", "feature"}, branches)

	onMain, err := repo.OnlyInVM(ctx, "main")
	require.NoError(t, err)
	require.Len(t, onMain, 1)
	assert.Contains(t, onMain[0], "vm on main")

	// feature does not exist on the host: compare against all host branches.
	onFeature, err := repo.OnlyInVM(ctx, "feature")
	require.NoError(t, err)
	assert.Len(t, onFeature, 2, "both VM commits are missing on the host")

	// After merging main on the host, only the feature commit remains VM-only.
	require.NoError(t, mergeBranch(ctx, repo, "main"))
	onMain, err = repo.OnlyInVM(ctx, "main")
	require.NoError(t, err)
	assert.Empty(t, onMain)
	onFeature, err = repo.OnlyInVM(ctx, "feature")
	require.NoError(t, err)
	require.Len(t, onFeature, 1)
	assert.Contains(t, onFeature[0], "vm feature")
}

func TestCommitListsIgnoreColorConfig(t *testing.T) {
	ctx := context.Background()
	dir := newHostRepo(t)
	gitIn(t, dir, "checkout", "-q", "-b", "vmwork")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644))
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "colored")
	gitIn(t, dir, "checkout", "-q", "main")
	gitIn(t, dir, "update-ref", RemoteRef("vmwork"), "vmwork")
	gitIn(t, dir, "branch", "-q", "-D", "vmwork")
	// color.ui=always would add escape sequences to every list that is parsed or shown.
	gitIn(t, dir, "config", "color.ui", "always")
	repo := Repo{Dir: dir}

	incoming, err := repo.IncomingCommits(ctx, RemoteRef("vmwork"))
	require.NoError(t, err)
	require.Len(t, incoming, 1)
	assert.NotContains(t, incoming[0], "\x1b")

	onlyInVM, err := repo.OnlyInVM(ctx, "vmwork")
	require.NoError(t, err)
	require.Len(t, onlyInVM, 1)
	assert.NotContains(t, onlyInVM[0], "\x1b")
	assert.Contains(t, onlyInVM[0], " colored")

	files, err := repo.ChangedFiles(ctx, RemoteRef("vmwork"))
	require.NoError(t, err)
	assert.Equal(t, []string{"a.txt"}, files)

	_, err = repo.OnlyInVM(ctx, "missing")
	require.Error(t, err, "a branch without vm/ ref cannot be listed")
}

func TestCommitListsIgnoreShowSignature(t *testing.T) {
	_, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("ssh-keygen not installed")
	}
	ctx := context.Background()
	dir := newHostRepo(t)
	key := filepath.Join(t.TempDir(), "key")
	out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput()
	require.NoError(t, err, "ssh-keygen: %s", out)

	// A signed VM commit; log.showSignature would add verification lines to the list.
	gitIn(t, dir, "checkout", "-q", "-b", "vmwork")
	gitIn(t, dir, "-c", "gpg.format=ssh", "-c", "user.signingKey="+key, "commit", "-q", "-S", "--allow-empty", "-m", "signed")
	gitIn(t, dir, "checkout", "-q", "main")
	gitIn(t, dir, "update-ref", RemoteRef("vmwork"), "vmwork")
	gitIn(t, dir, "branch", "-q", "-D", "vmwork")
	gitIn(t, dir, "config", "log.showSignature", "true")
	repo := Repo{Dir: dir}

	incoming, err := repo.IncomingCommits(ctx, RemoteRef("vmwork"))
	require.NoError(t, err)
	require.Len(t, incoming, 1)
	assert.Contains(t, incoming[0], "signed")

	onlyInVM, err := repo.OnlyInVM(ctx, "vmwork")
	require.NoError(t, err)
	require.Len(t, onlyInVM, 1)
	assert.Contains(t, onlyInVM[0], "signed")
}

func TestBackup(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}
	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))

	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "a.txt"), []byte("a\n"), 0o644))
	gitIn(t, guestPath, "add", ".")
	gitIn(t, guestPath, "commit", "-q", "-m", "vm only")
	require.NoError(t, repo.Fetch(ctx))
	vmHead := gitIn(t, hostDir, "rev-parse", "vm/main")

	ref, err := repo.Backup(ctx, "main", "20261202-120000")
	require.NoError(t, err)
	assert.Equal(t, "refs/kastl-backup/20261202-120000/main", ref)

	// Recreate the VM repository empty and fetch with prune: vm/main disappears, the backup stays.
	require.NoError(t, os.RemoveAll(guestPath))
	_, _, err = ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	require.NoError(t, repo.Fetch(ctx))
	assert.False(t, repo.HasRemoteBranch(ctx, "main"))
	assert.Equal(t, vmHead, gitIn(t, hostDir, "rev-parse", ref))
}

func TestFetchKeep(t *testing.T) {
	tests := []struct {
		name   string
		config []string // git config key/value pairs set in the host repository
	}{
		{name: "default"},
		{name: "fetch.prune", config: []string{"fetch.prune", "true"}},
		{name: "remote.vm.prune", config: []string{"remote.vm.prune", "true"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			hostDir := newHostRepo(t)
			guest := localGuest{home: t.TempDir()}
			guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
			require.NoError(t, err)
			repo := Repo{Dir: hostDir, RemoteURL: guestPath}
			require.NoError(t, repo.EnsureRemote(ctx))
			for i := 0; i < len(tt.config); i += 2 {
				gitIn(t, hostDir, "config", tt.config[i], tt.config[i+1])
			}
			require.NoError(t, repo.Push(ctx, nil))
			require.NoError(t, repo.Fetch(ctx))

			// VM repository recreated empty: FetchKeep keeps vm/main, also when the host
			// config asks git to prune; Fetch prunes it.
			require.NoError(t, os.RemoveAll(guestPath))
			_, _, err = ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
			require.NoError(t, err)

			require.NoError(t, repo.FetchKeep(ctx))
			assert.True(t, repo.HasRemoteBranch(ctx, "main"))
			require.NoError(t, repo.Fetch(ctx))
			assert.False(t, repo.HasRemoteBranch(ctx, "main"))
		})
	}
}

// mergeBranch fast-forwards HEAD to the current state of vm/<branch>.
func mergeBranch(ctx context.Context, repo Repo, branch string) error {
	base, err := repo.ResolveCommit(ctx, "HEAD")
	if err != nil {
		return err
	}
	head, err := repo.ResolveCommit(ctx, RemoteRef(branch))
	if err != nil {
		return err
	}
	current, err := repo.CurrentBranch(ctx)
	if err != nil {
		return err
	}
	return repo.MergeFastForward(ctx, current, base, head)
}

// newSyncedRepo returns a host repository whose main branch was pushed to a local guest repository.
func newSyncedRepo(t *testing.T) (Repo, string) {
	t.Helper()
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}

	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))
	return repo, guestPath
}

// commitFile writes name and commits it in dir.
func commitFile(t *testing.T, dir, name, msg string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(msg+"\n"), 0o644))
	gitIn(t, dir, "add", name)
	gitIn(t, dir, "commit", "-q", "-m", msg)
}

func TestMergeOnlyReviewedCommits(t *testing.T) {
	ctx := context.Background()
	repo, guestPath := newSyncedRepo(t)

	commitFile(t, guestPath, "reviewed.txt", "reviewed")
	require.NoError(t, repo.Fetch(ctx))
	base, err := repo.ResolveCommit(ctx, "HEAD")
	require.NoError(t, err)
	reviewed, err := repo.ResolveCommit(ctx, RemoteRef("main"))
	require.NoError(t, err)

	// A fetch while the review is open moves vm/main.
	commitFile(t, guestPath, "unreviewed.txt", "unreviewed")
	require.NoError(t, repo.Fetch(ctx))

	// Another branch at the same commit was checked out while the review was open: the
	// review named main, nothing is merged into the other one.
	gitIn(t, repo.Dir, "switch", "-q", "-c", "other")
	err = repo.MergeFastForward(ctx, "main", base, reviewed)
	require.ErrorContains(t, err, "other was checked out instead of main")
	assert.Equal(t, base, gitIn(t, repo.Dir, "rev-parse", "other"), "not merged")
	gitIn(t, repo.Dir, "switch", "-q", "--detach")
	err = repo.MergeFastForward(ctx, "main", base, reviewed)
	require.ErrorContains(t, err, "main is no longer checked out")
	gitIn(t, repo.Dir, "switch", "-q", "main")

	require.NoError(t, repo.MergeFastForward(ctx, "main", base, reviewed))
	assert.FileExists(t, filepath.Join(repo.Dir, "reviewed.txt"))
	assert.NoFileExists(t, filepath.Join(repo.Dir, "unreviewed.txt"), "only the reviewed commit may be merged")

	// HEAD moved since the review started: refuse.
	err = repo.MergeFastForward(ctx, "main", base, reviewed)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HEAD moved")
}

func TestVMTagsAreIgnored(t *testing.T) {
	ctx := context.Background()
	repo, guestPath := newSyncedRepo(t)

	commitFile(t, guestPath, "branch.txt", "branch commit")
	// A tag named like the remote-tracking branch, pointing to an older commit.
	gitIn(t, guestPath, "tag", "vm/main", "HEAD~1")
	gitIn(t, guestPath, "tag", "release", "HEAD")
	require.NoError(t, repo.Fetch(ctx))

	tags := gitIn(t, repo.Dir, "tag", "--list")
	assert.Empty(t, tags, "tags from the VM must not be fetched")

	// Even with a shadowing tag on the host, the VM branch resolves correctly.
	gitIn(t, repo.Dir, "tag", "vm/main", "HEAD")
	want := gitIn(t, guestPath, "rev-parse", "HEAD")
	got, err := repo.ResolveCommit(ctx, RemoteRef("main"))
	require.NoError(t, err)
	assert.Equal(t, want, got)

	branches, err := repo.RemoteBranches(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"main"}, branches, "an ambiguous name must not drop the branch")

	incoming, err := repo.Incoming(ctx, "main")
	require.NoError(t, err)
	require.Len(t, incoming, 1)
	assert.Contains(t, incoming[0], "branch commit")
}

func TestSensitiveFilesHookDirs(t *testing.T) {
	files := []string{"hooks/pre-commit", "hooksx/a", "main.go", "pre-push", "a/pre-push"}
	assert.Equal(t, []string{"hooks/pre-commit"}, SensitiveFiles(files, "hooks"))
	assert.Equal(t, []string{"hooks/pre-commit"}, SensitiveFiles(files, "Hooks/"))
	assert.Empty(t, SensitiveFiles(files, ""), "no hooks directory configured")
	assert.Equal(t, []string{"main.go", "pre-push"}, SensitiveFiles(files, "."), "hooks in the top level")
}

func TestHooksDir(t *testing.T) {
	ctx := context.Background()
	dir := newHostRepo(t)
	assert.Empty(t, HooksDir(ctx, dir), "default .git/hooks is not tracked")

	gitIn(t, dir, "config", "core.hooksPath", "tools/hooks")
	assert.Equal(t, "tools/hooks", HooksDir(ctx, dir))

	gitIn(t, dir, "config", "core.hooksPath", filepath.Join(dir, "abs", "hooks"))
	assert.Equal(t, "abs/hooks", HooksDir(ctx, dir))

	gitIn(t, dir, "config", "core.hooksPath", t.TempDir())
	assert.Empty(t, HooksDir(ctx, dir), "outside the work tree")

	gitIn(t, dir, "config", "core.hooksPath", "../elsewhere")
	assert.Empty(t, HooksDir(ctx, dir))

	assert.Empty(t, HooksDir(ctx, t.TempDir()), "no repository")
}

func TestFetchKeepMovesConflictingRefs(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}
	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	var output bytes.Buffer
	repo := Repo{Dir: hostDir, RemoteURL: guestPath, Output: &output}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))
	gitIn(t, guestPath, "checkout", "-q", "-b", "x")
	gitIn(t, guestPath, "commit", "-q", "--allow-empty", "-m", "on x")
	require.NoError(t, repo.Fetch(ctx))
	oldX := gitIn(t, hostDir, "rev-parse", RemoteRef("x"))

	// The VM renames x to x/y and commits: the kept vm/x would block vm/x/y.
	gitIn(t, guestPath, "branch", "-m", "x", "x/y")
	gitIn(t, guestPath, "commit", "-q", "--allow-empty", "-m", "on x/y")

	require.NoError(t, repo.FetchKeep(ctx))
	assert.True(t, repo.HasRemoteBranch(ctx, "x/y"))
	assert.False(t, repo.HasRemoteBranch(ctx, "x"))
	assert.True(t, repo.HasRemoteBranch(ctx, "main"))
	backups, err := repo.Backups(ctx)
	require.NoError(t, err)
	require.Len(t, backups, 1)
	assert.Equal(t, "x", backups[0].Branch)
	assert.Equal(t, oldX, backups[0].Head)
	assert.Contains(t, output.String(), "blocks a renamed VM branch")

	// Back again (x/y → x): vm/x/y is in the way now.
	gitIn(t, guestPath, "branch", "-m", "x/y", "x")
	require.NoError(t, repo.FetchKeep(ctx))
	assert.True(t, repo.HasRemoteBranch(ctx, "x"))
	backups, err = repo.Backups(ctx)
	require.NoError(t, err)
	assert.Len(t, backups, 2, "a second backup in another stamp directory")
}

func TestChangedFilesShowsIgnoredSubmodules(t *testing.T) {
	ctx := context.Background()
	sub := newHostRepo(t)
	dir := newHostRepo(t)
	gitIn(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "s")
	gitIn(t, dir, "config", "-f", ".gitmodules", "submodule.s.ignore", "all")
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "submodule")

	// VM side: only the gitlink moves.
	gitIn(t, dir, "checkout", "-q", "-b", "vmwork")
	gitIn(t, filepath.Join(dir, "s"), "commit", "-q", "--allow-empty", "-m", "bump")
	bumped := gitIn(t, filepath.Join(dir, "s"), "rev-parse", "HEAD")
	gitIn(t, dir, "update-index", "--cacheinfo", "160000,"+bumped+",s") // add skips ignored submodules.
	gitIn(t, dir, "commit", "-q", "-m", "bump")
	gitIn(t, dir, "checkout", "-q", "main")
	gitIn(t, dir, "config", "diff.ignoreSubmodules", "all")

	files, err := Repo{Dir: dir}.ChangedFiles(ctx, "vmwork")
	require.NoError(t, err)
	assert.Equal(t, []string{"s"}, files)
}

func TestSensitivityFor(t *testing.T) {
	ctx := context.Background()
	top := newHostRepo(t)
	project := filepath.Join(top, "proj")
	require.NoError(t, os.MkdirAll(filepath.Join(project, "tools", "githooks"), 0o755))
	require.NoError(t, os.Symlink("tools/githooks", filepath.Join(project, "hooks")))

	// A project folder below the git top level (monorepo), hooks through a tracked symlink.
	gitIn(t, top, "config", "core.hooksPath", "proj/hooks")
	s := SensitivityFor(ctx, project, filepath.Join(top, "Containerfile"))
	assert.Equal(t, "proj/", s.Prefix)
	assert.ElementsMatch(t, []string{"proj/hooks", "proj/tools/githooks", "Containerfile"}, s.Extra)

	files := []string{
		"proj/.kastl/config.yaml", "proj/scripts/build.sh", "proj/third_party/x", "proj/main.go",
		"proj/tools/githooks/pre-commit", "Containerfile", "other/scripts/x", ".kastl/config.yaml",
	}
	assert.ElementsMatch(t, []string{
		"proj/.kastl/config.yaml", "proj/scripts/build.sh", "proj/third_party/x",
		"proj/tools/githooks/pre-commit", "Containerfile", ".kastl/config.yaml", // Not other/scripts: anchored at the project.
	}, s.Files(files))

	// husky: core.hooksPath=.husky/_ runs the hooks of .husky.
	gitIn(t, top, "config", "core.hooksPath", "app/.husky/_")
	assert.Equal(t, []string{"app/.husky"}, SensitivityFor(ctx, top).Extra)
}

func TestBackupNeverOverwrites(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}
	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))
	require.NoError(t, repo.Fetch(ctx))

	ref, err := repo.Backup(ctx, "main", "20260101-000000")
	require.NoError(t, err)
	first := gitIn(t, hostDir, "rev-parse", ref)
	gitIn(t, guestPath, "commit", "-q", "--allow-empty", "-m", "later")
	require.NoError(t, repo.Fetch(ctx))
	_, err = repo.Backup(ctx, "main", "20260101-000000")
	require.Error(t, err, "same stamp and branch")
	assert.Equal(t, first, gitIn(t, hostDir, "rev-parse", ref), "the first backup is kept")
}

func TestDivergedResolvedByRebaseInVM(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}

	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	var output bytes.Buffer
	repo := Repo{Dir: hostDir, RemoteURL: guestPath, Output: &output}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))
	assert.Equal(t, gitIn(t, hostDir, "rev-parse", "main"), gitIn(t, guestPath, "rev-parse", "host/main"),
		"the VM has the host state as host/main")

	// Both sides commit.
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "vm.txt"), []byte("vm\n"), 0o644))
	gitIn(t, guestPath, "add", ".")
	gitIn(t, guestPath, "commit", "-q", "-m", "vm")
	require.NoError(t, os.WriteFile(filepath.Join(hostDir, "host.txt"), []byte("host\n"), 0o644))
	gitIn(t, hostDir, "add", ".")
	gitIn(t, hostDir, "commit", "-q", "-m", "host")

	// The push is rejected but brings host/main up to date.
	err = repo.Push(ctx, nil)
	var diverged *DivergedError
	require.ErrorAs(t, err, &diverged)
	assert.Equal(t, []string{"main"}, diverged.Branches)
	assert.Contains(t, err.Error(), "'git rebase host/main' in 'kastl shell'")
	assert.NotContains(t, err.Error(), "hint:", "git's output was streamed, not repeated")
	assert.Equal(t, gitIn(t, hostDir, "rev-parse", "main"), gitIn(t, guestPath, "rev-parse", "host/main"))
	assert.NoFileExists(t, filepath.Join(guestPath, "host.txt"), "the VM branch is untouched")

	// The merge says how to resolve it.
	require.NoError(t, repo.Fetch(ctx))
	err = mergeBranch(ctx, repo, "main")
	assert.ErrorContains(t, err, "the histories diverged: your main has commits the VM's are not based on. 'kastl push' puts it into the VM as host/main")

	// Rebased in the VM, the commits fast-forward on the host.
	gitIn(t, guestPath, "rebase", "-q", "host/main")
	require.NoError(t, repo.Fetch(ctx))
	require.NoError(t, mergeBranch(ctx, repo, "main"))
	assert.FileExists(t, filepath.Join(hostDir, "vm.txt"))
	assert.FileExists(t, filepath.Join(hostDir, "host.txt"))
	require.NoError(t, repo.Push(ctx, nil), "in sync again")
}

func TestDivergedBranches(t *testing.T) {
	stderr := "To kastl-x:src/x\n" +
		" ! [rejected]        main -> main (non-fast-forward)\n" +
		" ! [rejected]        dev -> dev (fetch first)\n" +
		" ! [remote rejected] wip -> wip (Working directory has unstaged changes)\n" +
		" ! [rejected]        other -> other (non-fast-forward)\n" +
		"hint: Updates were rejected"
	err := &GitError{Stderr: stderr}
	assert.Equal(t, []string{"main", "dev"}, divergedBranches(err, []string{"main", "dev", "wip"}))
	assert.Empty(t, divergedBranches(errors.New("other"), []string{"main"}))
}

// TestNewInVMAfterHostDeletedBranch replays a common flow: the host pushes dev, the VM
// works on dev, the host merges dev into main and deletes dev, the VM keeps working on
// dev. vm/main has nothing new, the VM's new work is only on vm/dev.
func TestNewInVMAfterHostDeletedBranch(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	gitIn(t, hostDir, "checkout", "-q", "-b", "dev")
	guest := localGuest{home: t.TempDir()}
	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "dev")
	require.NoError(t, err)
	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))

	gitIn(t, guestPath, "commit", "-q", "--allow-empty", "-m", "vm first")
	require.NoError(t, repo.Fetch(ctx))
	require.NoError(t, mergeBranch(ctx, repo, "dev"))
	assert.True(t, repo.HasLocalBranch(ctx, "dev"))

	// Host: merge dev into main, delete dev, push main into the VM.
	gitIn(t, hostDir, "checkout", "-q", "main")
	gitIn(t, hostDir, "merge", "-q", "--ff-only", "dev")
	gitIn(t, hostDir, "branch", "-q", "-d", "dev")
	require.NoError(t, repo.Push(ctx, nil))
	assert.False(t, repo.HasLocalBranch(ctx, "dev"))

	// The VM keeps working on dev.
	gitIn(t, guestPath, "commit", "-q", "--allow-empty", "-m", "vm second")
	require.NoError(t, repo.Fetch(ctx))

	incoming, err := repo.Incoming(ctx, "main")
	require.NoError(t, err)
	assert.Empty(t, incoming, "nothing new on vm/main")

	found, unchecked, err := repo.NewInVM(ctx, "main", 0)
	require.NoError(t, err)
	assert.Zero(t, unchecked)
	require.Len(t, found, 1)
	assert.Equal(t, "dev", found[0].Branch)
	require.Len(t, found[0].Commits, 1, "the merged commit is on main already")
	assert.Contains(t, found[0].Commits[0], "vm second")

	// 'kastl merge dev' on main fast-forwards main.
	require.NoError(t, mergeBranch(ctx, repo, "dev"))
	found, _, err = repo.NewInVM(ctx, "main", 0)
	require.NoError(t, err)
	assert.Empty(t, found)
}

func TestNewInVMOrderAndLimit(t *testing.T) {
	ctx := context.Background()
	dir := newHostRepo(t)
	for _, branch := range []string{"b", "a", "c"} {
		gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "on "+branch)
		gitIn(t, dir, "update-ref", RemoteRef(branch), "HEAD")
		gitIn(t, dir, "reset", "-q", "--hard", "HEAD~1")
	}
	repo := Repo{Dir: dir}

	found, unchecked, err := repo.NewInVM(ctx, "c", 0)
	require.NoError(t, err)
	assert.Zero(t, unchecked)
	var names []string
	for _, b := range found {
		names = append(names, b.Branch)
	}
	assert.Equal(t, []string{"c", "a", "b"}, names, "the given branch first, then by name")

	found, unchecked, err = repo.NewInVM(ctx, "b", 2)
	require.NoError(t, err)
	assert.Equal(t, 1, unchecked)
	require.Len(t, found, 2)
	assert.Equal(t, "b", found[0].Branch)
	assert.Equal(t, "a", found[1].Branch)

	assert.False(t, repo.HasLocalBranch(ctx, "a"))
	assert.True(t, repo.HasLocalBranch(ctx, "main"))
}

func TestParseSymrefHead(t *testing.T) {
	tests := []struct {
		name, out, want string
	}{
		{"branch", "ref: refs/heads/dev\tHEAD\n0123abcd\tHEAD", "dev"},
		{"slash in name", "ref: refs/heads/feature/x\tHEAD", "feature/x"},
		{"detached", "0123abcd\tHEAD", ""},
		{"empty", "", ""},
		{"not HEAD", "ref: refs/heads/dev\trefs/remotes/x", ""},
		{"not a branch", "ref: refs/tags/v1\tHEAD", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, parseSymrefHead(tt.out))
		})
	}
}

func TestGuestBranch(t *testing.T) {
	ctx := context.Background()
	hostDir := newHostRepo(t)
	guest := localGuest{home: t.TempDir()}
	guestPath, _, err := ensureGuestRepo(ctx, guest, RepoName(hostDir), "main")
	require.NoError(t, err)
	repo := Repo{Dir: hostDir, RemoteURL: guestPath}
	require.NoError(t, repo.EnsureRemote(ctx))
	require.NoError(t, repo.Push(ctx, nil))

	branch, err := repo.GuestBranch(ctx)
	require.NoError(t, err)
	assert.Equal(t, "main", branch)

	gitIn(t, guestPath, "checkout", "-q", "-b", "dev")
	branch, err = repo.GuestBranch(ctx)
	require.NoError(t, err)
	assert.Equal(t, "dev", branch)

	gitIn(t, guestPath, "checkout", "-q", "--detach")
	branch, err = repo.GuestBranch(ctx)
	require.NoError(t, err)
	assert.Empty(t, branch)

	_, err = Repo{Dir: newHostRepo(t)}.GuestBranch(ctx)
	require.Error(t, err, "no vm remote")
}

func TestFastForwards(t *testing.T) {
	ctx := context.Background()
	dir := newHostRepo(t)
	repo := Repo{Dir: dir}
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "vm")
	gitIn(t, dir, "update-ref", RemoteRef("dev"), "HEAD")
	gitIn(t, dir, "reset", "-q", "--hard", "HEAD~1")
	assert.True(t, repo.FastForwards(ctx, "dev"))

	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "host")
	assert.False(t, repo.FastForwards(ctx, "dev"), "diverged")
	assert.False(t, repo.FastForwards(ctx, "missing"))
}

func TestBranchesFingerprint(t *testing.T) {
	ctx := context.Background()
	dir := newHostRepo(t)
	repo := Repo{Dir: dir}
	first, err := repo.BranchesFingerprint(ctx)
	require.NoError(t, err)
	again, err := repo.BranchesFingerprint(ctx)
	require.NoError(t, err)
	assert.Equal(t, first, again)

	gitIn(t, dir, "update-ref", RemoteRef("dev"), "HEAD")
	withVM, err := repo.BranchesFingerprint(ctx)
	require.NoError(t, err)
	assert.NotEqual(t, first, withVM, "a fetched VM branch")

	gitIn(t, dir, "tag", "v1")
	tagged, err := repo.BranchesFingerprint(ctx)
	require.NoError(t, err)
	assert.Equal(t, withVM, tagged, "tags do not matter")

	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "moved")
	moved, err := repo.BranchesFingerprint(ctx)
	require.NoError(t, err)
	assert.NotEqual(t, withVM, moved, "a moved host branch")

	_, err = Repo{Dir: t.TempDir()}.BranchesFingerprint(ctx)
	require.Error(t, err)
}
