package gitguard

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestNeutralize(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, root string)
		rel     string
		want    []Finding
		exists  []string
	}{
		{name: "clean tree", prepare: func(t *testing.T, root string) {
			mkdir(t, root, "out/bin")
			write(t, root, "out/bin/tool", "x")
			write(t, root, "out/.gitignore", "*") // Not a repository marker.
		}},
		{
			name:    ".git directory",
			prepare: func(t *testing.T, root string) { mkdir(t, root, "out/x/.git/hooks") },
			want:    []Finding{{Path: "out/x/.git", Blocked: "out/x/.git.kastl-blocked"}},
			exists:  []string{"out/x/.git.kastl-blocked/hooks"},
		},
		{
			name:    ".git file",
			prepare: func(t *testing.T, root string) { write(t, root, "a/.git", "gitdir: /elsewhere\n") },
			want:    []Finding{{Path: "a/.git", Blocked: "a/.git.kastl-blocked"}},
		},
		{
			name: ".git symlink",
			prepare: func(t *testing.T, root string) {
				mkdir(t, root, "a")
				require.NoError(t, os.Symlink("/nonexistent", filepath.Join(root, "a", ".git")))
			},
			want: []Finding{{Path: "a/.git", Blocked: "a/.git.kastl-blocked"}},
		},
		{
			name:    "in the root",
			prepare: func(t *testing.T, root string) { mkdir(t, root, ".git") },
			want:    []Finding{{Path: ".git", Blocked: ".git.kastl-blocked"}},
		},
		{
			name: "bare repository",
			prepare: func(t *testing.T, root string) {
				mkdir(t, root, "repo.git/objects")
				mkdir(t, root, "repo.git/refs")
				write(t, root, "repo.git/HEAD", "ref: refs/heads/main\n")
			},
			want:   []Finding{{Path: "repo.git/HEAD", Blocked: "repo.git/HEAD.kastl-blocked"}},
			exists: []string{"repo.git/objects", "repo.git/refs"},
		},
		{
			name: "HEAD without repository layout",
			prepare: func(t *testing.T, root string) {
				// The reflogs of a .git: HEAD and refs, but no objects.
				write(t, root, "logs/HEAD", "x")
				write(t, root, "logs/refs/heads/main", "x")
			},
		},
		{
			name: "blocked name taken",
			prepare: func(t *testing.T, root string) {
				mkdir(t, root, "a/.git")
				write(t, root, "a/.git.kastl-blocked", "earlier")
			},
			want: []Finding{{Path: "a/.git", Blocked: "a/.git.kastl-blocked-2"}},
		},
		{
			name: "only below rel",
			prepare: func(t *testing.T, root string) {
				mkdir(t, root, "a/.git")
				mkdir(t, root, "b/c/.git")
			},
			rel:    "b",
			want:   []Finding{{Path: "b/c/.git", Blocked: "b/c/.git.kastl-blocked"}},
			exists: []string{"a/.git"},
		},
		{
			name: "renamed .git is disarmed",
			prepare: func(t *testing.T, root string) {
				for _, rel := range []string{"a/.git", "a/.git/modules/sub", "a/.git/worktrees/wt"} {
					write(t, root, rel+"/HEAD", "ref: refs/heads/main\n")
				}
				for _, rel := range []string{"a/.git", "a/.git/modules/sub"} {
					mkdir(t, root, rel+"/objects")
					mkdir(t, root, rel+"/refs")
				}
				write(t, root, "a/.git/worktrees/wt/commondir", "../..\n")
			},
			// One finding: the content of the .git is covered by it.
			want: []Finding{{Path: "a/.git", Blocked: "a/.git.kastl-blocked"}},
			exists: []string{
				"a/.git.kastl-blocked/HEAD.kastl-blocked",
				"a/.git.kastl-blocked/modules/sub/HEAD.kastl-blocked",
				"a/.git.kastl-blocked/worktrees/wt/HEAD.kastl-blocked",
			},
		},
		{name: "missing rel", rel: "gone"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if tt.prepare != nil {
				tt.prepare(t, root)
			}
			findings, err := neutralize(t, root, tt.rel)
			require.NoError(t, err)
			assert.Equal(t, tt.want, findings)
			for _, f := range tt.want {
				_, err := os.Lstat(filepath.Join(root, f.Path))
				assert.ErrorIs(t, err, os.ErrNotExist, f.Path)
			}
			for _, rel := range tt.exists {
				_, err := os.Lstat(filepath.Join(root, rel))
				assert.NoError(t, err, rel)
			}
		})
	}
}

func TestNeutralizeDoesNotFollowSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	mkdir(t, outside, "project/.git")
	// The VM points a directory of the mount at a repository outside of it.
	require.NoError(t, os.Symlink(filepath.Join(outside, "project"), filepath.Join(root, "link")))

	findings, err := neutralize(t, root, "")
	require.NoError(t, err)
	assert.Empty(t, findings)
	assert.DirExists(t, filepath.Join(outside, "project", ".git"), "never renamed through a symlink")

	findings, err = neutralize(t, root, "link")
	require.NoError(t, err, "a symlinked start is skipped")
	assert.Empty(t, findings)
	assert.DirExists(t, filepath.Join(outside, "project", ".git"))
}

func TestNeutralizedRepositoryIsIgnoredByGit(t *testing.T) {
	_, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	repo := filepath.Join(root, "out", "x")
	mkdir(t, root, "out/x")
	out, err := exec.Command("git", "init", "-q", repo).CombinedOutput()
	require.NoError(t, err, string(out))
	bare := filepath.Join(root, "out", "bare.git")
	out, err = exec.Command("git", "init", "-q", "--bare", bare).CombinedOutput()
	require.NoError(t, err, string(out))

	findings, err := neutralize(t, root, "")
	require.NoError(t, err)
	assert.Len(t, findings, 2)

	for _, dir := range []string{repo, filepath.Join(repo, ".git.kastl-blocked"), bare} {
		cmd := exec.Command("git", "rev-parse", "--git-dir")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CEILING_DIRECTORIES="+root)
		out, err := cmd.CombinedOutput()
		assert.Error(t, err, "%s is still a repository: %s", dir, out)
	}
}

func TestOpenMissingRoot(t *testing.T) {
	_, err := Open(filepath.Join(t.TempDir(), "missing"))
	assert.Error(t, err)
}

// mkdir creates the directory rel below root.
func mkdir(t *testing.T, root, rel string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(root, rel), 0o755))
}

// write creates the file rel below root with its parent directories.
func write(t *testing.T, root, rel, content string) {
	t.Helper()
	mkdir(t, root, filepath.Dir(rel))
	require.NoError(t, os.WriteFile(filepath.Join(root, rel), []byte(content), 0o644))
}

func TestNeutralizeDir(t *testing.T) {
	root := t.TempDir()
	mkdir(t, root, "a/.git")
	mkdir(t, root, "a/b/.git")

	findings, err := neutralizeDir(t, root, "a")
	require.NoError(t, err)
	assert.Equal(t, []Finding{{Path: "a/.git", Blocked: "a/.git.kastl-blocked"}}, findings)
	assert.DirExists(t, filepath.Join(root, "a", "b", ".git"), "subdirectories are not checked")
}

func TestFind(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, root string)
		want    string
	}{
		{name: "clean", prepare: func(t *testing.T, root string) { write(t, root, "a/b/file", "x") }},
		{name: ".git", prepare: func(t *testing.T, root string) { mkdir(t, root, "a/b/.git") }, want: "a/b/.git"},
		{name: "root .git", prepare: func(t *testing.T, root string) { write(t, root, ".git", "gitdir: x") }, want: ".git"},
		{
			name: "bare",
			prepare: func(t *testing.T, root string) {
				mkdir(t, root, "m.git/objects")
				mkdir(t, root, "m.git/refs")
				write(t, root, "m.git/HEAD", "ref: refs/heads/main\n")
			},
			want: "m.git/HEAD",
		},
		{
			name: "worktree",
			prepare: func(t *testing.T, root string) {
				write(t, root, "wt/HEAD", "x")
				write(t, root, "wt/commondir", "x")
			},
			want: "wt/HEAD",
		},
		{
			name: "symlink not followed",
			prepare: func(t *testing.T, root string) {
				outside := t.TempDir()
				mkdir(t, outside, ".git")
				require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			tt.prepare(t, root)
			before := listTree(t, root)
			found, err := Find(root)
			require.NoError(t, err)
			assert.Equal(t, tt.want, found)
			assert.Equal(t, before, listTree(t, root), "nothing changed")
		})
	}

	_, err := Find(filepath.Join(t.TempDir(), "missing"))
	assert.Error(t, err)
}

// listTree returns all paths below root.
func listTree(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	require.NoError(t, filepath.WalkDir(root, func(path string, _ os.DirEntry, err error) error {
		paths = append(paths, path)
		return err
	}))
	return paths
}

func TestDeepTree(t *testing.T) {
	root := t.TempDir()
	deep := ""
	for i := 0; i < 1000; i++ {
		deep = filepath.Join(deep, "d")
	}
	mkdir(t, root, filepath.Join(deep, ".git"))

	found, err := Find(root)
	require.NoError(t, err)
	assert.Equal(t, filepath.ToSlash(filepath.Join(deep, ".git")), found)

	findings, err := neutralize(t, root, "")
	require.NoError(t, err)
	require.Len(t, findings, 1)
	assert.Equal(t, filepath.ToSlash(filepath.Join(deep, ".git.kastl-blocked")), findings[0].Blocked)
}

// openGuard opens a guard for root, closed with the test.
func openGuard(t *testing.T, root string) *Guard {
	t.Helper()
	guard, err := Open(root)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, guard.Close()) })
	return guard
}

// neutralize runs Guard.Neutralize on root and checks that no problem remained.
func neutralize(t *testing.T, root, rel string) ([]Finding, error) {
	t.Helper()
	result, err := openGuard(t, root).Neutralize(context.Background(), rel)
	assert.Empty(t, result.Problems)
	return result.Findings, err
}

// neutralizeDir runs Guard.NeutralizeDir on root and checks that no problem remained.
func neutralizeDir(t *testing.T, root, rel string) ([]Finding, error) {
	t.Helper()
	result, err := openGuard(t, root).NeutralizeDir(context.Background(), rel)
	assert.Empty(t, result.Problems)
	return result.Findings, err
}

// chmod changes the mode of rel below root and restores a removable one after the test.
func chmod(t *testing.T, root, rel string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, rel)
	require.NoError(t, os.Chmod(path, mode))
	t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
}

// mode returns the permission bits of rel below root.
func mode(t *testing.T, root, rel string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(filepath.Join(root, rel))
	require.NoError(t, err)
	return info.Mode().Perm()
}

func TestPermissionsDoNotHideRepositories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	tests := []struct {
		name    string
		prepare func(t *testing.T, root string)
		// find is the result of Find, findErr whether it fails instead.
		find    string
		findErr bool
		want    []Finding
		// modes are the permissions afterwards.
		modes map[string]os.FileMode
	}{
		{
			// git finds d/.git with a stat, which needs only search permission.
			name: "search only",
			prepare: func(t *testing.T, root string) {
				mkdir(t, root, "d/.git")
				chmod(t, root, "d", 0o300)
			},
			find:  "d/.git",
			want:  []Finding{{Path: "d/.git", Blocked: "d/.git.kastl-blocked"}},
			modes: map[string]os.FileMode{"d": 0o700},
		},
		{
			name: "search only, repository deeper",
			prepare: func(t *testing.T, root string) {
				mkdir(t, root, "d/e/.git")
				chmod(t, root, "d", 0o100)
			},
			findErr: true, // Cannot be listed: Find must not call it clean.
			want:    []Finding{{Path: "d/e/.git", Blocked: "d/e/.git.kastl-blocked"}},
			modes:   map[string]os.FileMode{"d": 0o500},
		},
		{
			name: "read only",
			prepare: func(t *testing.T, root string) {
				mkdir(t, root, "d/.git")
				chmod(t, root, "d", 0o555)
			},
			find:  "d/.git",
			want:  []Finding{{Path: "d/.git", Blocked: "d/.git.kastl-blocked"}},
			modes: map[string]os.FileMode{"d": 0o555}, // Writable only for the rename.
		},
		{
			name: "no permissions",
			prepare: func(t *testing.T, root string) {
				mkdir(t, root, "d/.git")
				chmod(t, root, "d", 0o000)
			},
			// Git on the host runs as the same user and cannot enter it, nor can Find.
			find:  "",
			want:  []Finding{{Path: "d/.git", Blocked: "d/.git.kastl-blocked"}},
			modes: map[string]os.FileMode{"d": 0o500},
		},
		{
			name: "readable without search",
			prepare: func(t *testing.T, root string) {
				mkdir(t, root, "d/e/.git")
				chmod(t, root, "d", 0o400)
			},
			find:  "",
			want:  []Finding{{Path: "d/e/.git", Blocked: "d/e/.git.kastl-blocked"}},
			modes: map[string]os.FileMode{"d": 0o500},
		},
		{
			name: "bare repository without read permission",
			prepare: func(t *testing.T, root string) {
				mkdir(t, root, "b/objects")
				mkdir(t, root, "b/refs")
				write(t, root, "b/HEAD", "ref: refs/heads/main\n")
				chmod(t, root, "b", 0o300)
			},
			find:  "b/HEAD",
			want:  []Finding{{Path: "b/HEAD", Blocked: "b/HEAD.kastl-blocked"}},
			modes: map[string]os.FileMode{"b": 0o700},
		},
		{
			name: "root without permissions",
			prepare: func(t *testing.T, root string) {
				mkdir(t, root, ".git")
				chmod(t, root, ".", 0o000)
			},
			want:  []Finding{{Path: ".git", Blocked: ".git.kastl-blocked"}},
			modes: map[string]os.FileMode{".": 0o500},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			tt.prepare(t, root)

			found, err := Find(root)
			if tt.findErr {
				assert.ErrorIs(t, err, ErrNotListable)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.find, found)
			}

			findings, err := neutralize(t, root, "")
			require.NoError(t, err)
			assert.Equal(t, tt.want, findings)
			for rel, want := range tt.modes {
				assert.Equal(t, want, mode(t, root, rel), rel)
			}
		})
	}
}

func TestFindProbesUnlistableDirectories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	root := t.TempDir()
	mkdir(t, root, "d/sub")
	chmod(t, root, "d", 0o100)

	before := mode(t, root, "d")
	_, err := Find(root)
	require.ErrorIs(t, err, ErrNotListable)
	assert.Contains(t, err.Error(), "d: ")
	assert.Equal(t, before, mode(t, root, "d"), "Find changes nothing")
}

func TestOpenRefusesSymlinks(t *testing.T) {
	dir := t.TempDir()
	mkdir(t, dir, "real/.git")
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(filepath.Join(dir, "real"), link))

	for _, root := range []string{link, filepath.Join(link, ".")} {
		_, err := Open(root)
		assert.Error(t, err, root)
		_, err = Find(root)
		assert.Error(t, err, root)
	}
	assert.DirExists(t, filepath.Join(dir, "real", ".git"))
}

func TestGuardKeepsItsRoot(t *testing.T) {
	// A writable mount nested in another one: the guest swaps the inner root for a symlink
	// to a repository of the host after the guard opened it.
	outer := t.TempDir()
	host := t.TempDir()
	mkdir(t, host, "project/.git")
	mkdir(t, outer, "inner")
	guard := openGuard(t, filepath.Join(outer, "inner"))

	require.NoError(t, os.Rename(filepath.Join(outer, "inner"), filepath.Join(outer, "moved")))
	require.NoError(t, os.Symlink(filepath.Join(host, "project"), filepath.Join(outer, "inner")))
	mkdir(t, outer, "moved/x/.git")

	result, err := guard.Neutralize(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, []Finding{{Path: "x/.git", Blocked: "x/.git.kastl-blocked"}}, result.Findings)
	assert.DirExists(t, filepath.Join(host, "project", ".git"), "never renamed through the symlink")
	assert.DirExists(t, filepath.Join(outer, "moved", "x", ".git.kastl-blocked"))

	fd, err := guard.DupRoot()
	require.NoError(t, err)
	defer unix.Close(fd)
	var stat, want unix.Stat_t
	require.NoError(t, unix.Fstat(fd, &stat))
	require.NoError(t, unix.Stat(filepath.Join(outer, "moved"), &want))
	assert.Equal(t, want.Ino, stat.Ino, "the duplicate names the same directory")
}

func TestMarkersOfAnyCase(t *testing.T) {
	// On case-insensitive filesystems Git finds these as well.
	root := t.TempDir()
	mkdir(t, root, "a/.GIT")
	mkdir(t, root, "b/Objects")
	mkdir(t, root, "b/REFS")
	write(t, root, "b/head", "ref: refs/heads/main\n")

	found, err := Find(root)
	require.NoError(t, err)
	assert.Contains(t, []string{"a/.GIT", "b/head"}, found, "directory order")

	findings, err := neutralize(t, root, "")
	require.NoError(t, err)
	assert.ElementsMatch(t, []Finding{
		{Path: "a/.GIT", Blocked: "a/.GIT.kastl-blocked"},
		{Path: "b/head", Blocked: "b/head.kastl-blocked"},
	}, findings)
}

func TestNeutralizeUnderUnsearchableParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	tests := []struct {
		name string
		// mode is set on p, which holds s/.git.
		mode os.FileMode
		// rel is checked, as after an event of the directory s.
		rel string
	}{
		{name: "no permissions", mode: 0o000, rel: "p/s"},
		{name: "read write only", mode: 0o600, rel: "p/s"},
		{name: "deeper", mode: 0o600, rel: "p/s/t"},
		{name: "root", mode: 0o600, rel: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			mkdir(t, root, "p/s/.git")
			mkdir(t, root, "p/s/t/.git")
			guard := openGuard(t, root)
			// The guest takes the search permission of p before the guard handles the event.
			chmod(t, root, "p", tt.mode)

			result, err := guard.Neutralize(context.Background(), tt.rel)
			require.NoError(t, err)
			assert.Empty(t, result.Problems)
			want := Finding{Path: "p/s/t/.git", Blocked: "p/s/t/.git.kastl-blocked"}
			assert.Contains(t, result.Findings, want)
			if tt.rel != "p/s/t" {
				assert.Contains(t, result.Findings, Finding{Path: "p/s/.git", Blocked: "p/s/.git.kastl-blocked"})
			}
			assert.Equal(t, tt.mode|0o500, mode(t, root, "p"), "made searchable and readable")
		})
	}
}

func TestNeutralizeRootMadeUnsearchable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	root := t.TempDir()
	mkdir(t, root, "a/.git")
	guard := openGuard(t, root)
	chmod(t, root, ".", 0o600)

	result, err := guard.Neutralize(context.Background(), "a")
	require.NoError(t, err)
	assert.Empty(t, result.Problems)
	assert.Equal(t, []Finding{{Path: "a/.git", Blocked: "a/.git.kastl-blocked"}}, result.Findings)
	assert.Equal(t, os.FileMode(0o700), mode(t, root, "."))
}

// mkdirDeep creates depth nested directories named name below root, without full paths
// (they exceed PATH_MAX), and returns the relative path of the deepest.
func mkdirDeep(t *testing.T, root, name string, depth int) string {
	t.Helper()
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	rel := ""
	for range depth {
		err = unix.Mkdirat(fd, name, 0o755)
		require.NoError(t, err)
		next, err := unix.Openat(fd, name, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))
		fd = next
		rel = filepath.Join(rel, name)
	}
	require.NoError(t, unix.Close(fd))
	return rel
}

func TestRenameFree(t *testing.T) {
	failWith := func(err error) func(int, string, int, string, uint) error {
		return func(int, string, int, string, uint) error { return err }
	}
	randomName := `^\.git\.kastl-blocked-[0-9a-f]{16}$`
	tests := []struct {
		name      string
		taken     int // numbered names taken in advance
		renameat2 func(int, string, int, string, uint) error
		missing   bool
		want      string // regular expression of the new name, "" for none
		wantErr   string
	}{
		{name: "free", want: `^\.git\.kastl-blocked$`},
		{name: "first taken", taken: 1, want: `^\.git\.kastl-blocked-2$`},
		// The guest takes every predictable name in advance (or recreates .git that often).
		{name: "numbered names taken", taken: 3 * numberedRenameAttempts, want: randomName},
		{
			name: "no RENAME_NOREPLACE",
			renameat2: func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
				if flags != 0 {
					return unix.EINVAL
				}
				return unix.Renameat(olddirfd, oldpath, newdirfd, newpath)
			},
			want: randomName,
		},
		{name: "gone", missing: true},
		{name: "failure", renameat2: failWith(unix.EROFS), wantErr: "rename: read-only file system"},
		{name: "never free", renameat2: failWith(unix.EEXIST), wantErr: "rename: no free name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if !tt.missing {
				mkdir(t, root, ".git")
			}
			for i := 1; i <= tt.taken; i++ {
				name := ".git.kastl-blocked"
				if i > 1 {
					name += fmt.Sprintf("-%d", i)
				}
				write(t, root, name, "taken")
			}
			renameat2 := tt.renameat2
			if renameat2 == nil {
				renameat2 = unix.Renameat2
			}
			fd := openDir(t, root)

			target, err := renameFree(fd, ".git", renameat2)
			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.want == "" {
				assert.Empty(t, target)
				return
			}
			assert.Regexp(t, tt.want, target)
			assert.DirExists(t, filepath.Join(root, target))
			assert.NoDirExists(t, filepath.Join(root, ".git"))
		})
	}
}

func TestBareRepositoryLayouts(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, dir string)
		want    []string // renamed markers in dir
	}{
		{
			// Git only checks access(objects|refs, X_OK): executable files are enough.
			name: "objects and refs executable files",
			prepare: func(t *testing.T, dir string) {
				write(t, dir, "HEAD", "ref: refs/heads/main\n")
				executable(t, dir, "objects")
				executable(t, dir, "refs")
			},
			want: []string{"HEAD"},
		},
		{
			// On a case-sensitive filesystem a file of another case must not hide objects/.
			name: "case variant listed last",
			prepare: func(t *testing.T, dir string) {
				mkdir(t, dir, "objects")
				mkdir(t, dir, "refs")
				write(t, dir, "HEAD", "ref: refs/heads/main\n")
				write(t, dir, "Objects", "x")
				write(t, dir, "OBJECTS", "x")
				write(t, dir, "Refs", "x")
			},
			want: []string{"HEAD"},
		},
		{
			name: "every case variant of HEAD",
			prepare: func(t *testing.T, dir string) {
				mkdir(t, dir, "objects")
				mkdir(t, dir, "refs")
				write(t, dir, "HEAD", "ref: refs/heads/main\n")
				write(t, dir, "head", "x")
			},
			want: []string{"HEAD", "head"},
		},
		{
			name: "HEAD directory",
			prepare: func(t *testing.T, dir string) {
				mkdir(t, dir, "HEAD")
				mkdir(t, dir, "objects")
				mkdir(t, dir, "refs")
			},
			want: []string{"HEAD"},
		},
		{
			name: "worktree",
			prepare: func(t *testing.T, dir string) {
				write(t, dir, "HEAD", "x")
				write(t, dir, "commondir", "x")
			},
			want: []string{"HEAD"},
		},
		{
			// ext4 casefold folds ſ (U+017F) to s.
			name: "long s",
			prepare: func(t *testing.T, dir string) {
				write(t, dir, "HEAD", "x")
				mkdir(t, dir, "objectſ")
				mkdir(t, dir, "refſ")
			},
			want: []string{"HEAD"},
		},
		{
			// Older ext4 casefold ignores zero width characters.
			name: "ignorable code points",
			prepare: func(t *testing.T, dir string) {
				write(t, dir, "HE\u200dAD", "x")
				write(t, dir, "common\u200bdir", "x")
			},
			want: []string{"HE\u200dAD"},
		},
		{
			name: "only objects",
			prepare: func(t *testing.T, dir string) {
				write(t, dir, "HEAD", "x")
				mkdir(t, dir, "objects")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			mkdir(t, root, "r")
			tt.prepare(t, filepath.Join(root, "r"))

			found, err := Find(root)
			require.NoError(t, err)
			if len(tt.want) == 0 {
				assert.Empty(t, found)
			} else {
				assert.Contains(t, tt.want, path.Base(found))
			}

			findings, err := neutralize(t, root, "")
			require.NoError(t, err)
			var want []Finding
			for _, name := range tt.want {
				want = append(want, Finding{Path: "r/" + name, Blocked: "r/" + name + blockedSuffix})
			}
			assert.ElementsMatch(t, want, findings)
		})
	}
}

func TestGitDirVariants(t *testing.T) {
	root := t.TempDir()
	mkdir(t, root, "a/.git")
	mkdir(t, root, "a/.GIT")
	write(t, root, "a/.g\u200bit", "gitdir: x")
	write(t, root, "a/.Git️", "gitdir: x")

	findings, err := neutralize(t, root, "")
	require.NoError(t, err)
	assert.ElementsMatch(t, []Finding{
		{Path: "a/.git", Blocked: "a/.git.kastl-blocked"},
		{Path: "a/.GIT", Blocked: "a/.GIT.kastl-blocked"},
		{Path: "a/.g\u200bit", Blocked: "a/.g\u200bit.kastl-blocked"},
		{Path: "a/.Git️", Blocked: "a/.Git️.kastl-blocked"},
	}, findings)
}

// executable creates the executable file rel below root.
func executable(t *testing.T, root, rel string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(root, rel), nil, 0o755))
}

func TestExecutableFilesLayoutIsARepository(t *testing.T) {
	_, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "r")
	write(t, dir, "HEAD", "ref: refs/heads/main\n")
	executable(t, dir, "objects")
	executable(t, dir, "refs")
	write(t, dir, "config", "[core]\n\trepositoryformatversion = 0\n\tbare = true\n")

	gitDirOf := func() (string, error) {
		cmd := exec.Command("git", "rev-parse", "--git-dir")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CEILING_DIRECTORIES="+root)
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	out, err := gitDirOf()
	require.NoError(t, err, "git recognizes the layout: %s", out)

	findings, err := neutralize(t, root, "")
	require.NoError(t, err)
	assert.Equal(t, []Finding{{Path: "r/HEAD", Blocked: "r/HEAD.kastl-blocked"}}, findings)
	out, err = gitDirOf()
	assert.Error(t, err, "still a repository: %s", out)
}

func TestMarkerNames(t *testing.T) {
	tests := []struct {
		name  string
		want  marker
		maybe bool
	}{
		{name: ".git", want: gitMarker, maybe: true},
		{name: ".GiT", want: gitMarker, maybe: true},
		{name: ".g\u200bit", want: gitMarker, maybe: true},
		{name: "head", want: headMarker, maybe: true},
		{name: "OBJECTS", want: objectsMarker, maybe: true},
		{name: "objectſ", want: objectsMarker, maybe: true},
		{name: "Refs", want: refsMarker, maybe: true},
		{name: "CommonDir", want: commondirMarker, maybe: true},
		{name: "commondır", want: noMarker, maybe: true}, // Dotless ı: only some filesystems.
		{name: "git", want: noMarker},
		{name: ".gitignore", want: noMarker},
		{name: "HEADS", want: noMarker},
		{name: "", want: noMarker},
		{name: strings.Repeat("\u200b", 100) + ".git", want: noMarker, maybe: true}, // Longer than NAME_MAX.
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, markerOf(tt.name))
			assert.Equal(t, tt.maybe, MayBeMarker(tt.name))
			assert.Equal(t, tt.want == gitMarker, IsGitDirName(tt.name))
		})
	}
}

func TestNextDirent(t *testing.T) {
	entry := func(ino uint64, typ byte, name string) []byte {
		reclen := (direntNameOffset + len(name) + 1 + 7) &^ 7
		buf := make([]byte, reclen)
		binary.NativeEndian.PutUint64(buf[direntInoOffset:], ino)
		binary.NativeEndian.PutUint16(buf[direntReclenOffset:], uint16(reclen))
		buf[direntTypeOffset] = typ
		copy(buf[direntNameOffset:], name)
		return buf
	}
	buf := slices.Concat(entry(1, unix.DT_DIR, "a"), entry(0, unix.DT_REG, "deleted"), entry(2, unix.DT_UNKNOWN, "longer-name"))

	name, typ, rest, ok := nextDirent(buf)
	require.True(t, ok)
	assert.Equal(t, "a", name)
	assert.Equal(t, byte(unix.DT_DIR), typ)
	name, _, rest, ok = nextDirent(rest)
	require.True(t, ok)
	assert.Empty(t, name, "no inode: deleted")
	name, typ, rest, ok = nextDirent(rest)
	require.True(t, ok)
	assert.Equal(t, "longer-name", name)
	assert.Equal(t, byte(unix.DT_UNKNOWN), typ)
	_, _, _, ok = nextDirent(rest)
	assert.False(t, ok, "end")

	_, _, _, ok = nextDirent(buf[:10])
	assert.False(t, ok, "truncated header")
	broken := entry(1, unix.DT_DIR, "a")
	binary.NativeEndian.PutUint16(broken[direntReclenOffset:], 200)
	_, _, _, ok = nextDirent(broken)
	assert.False(t, ok, "record longer than the buffer")

	mode, known := direntType(unix.DT_UNKNOWN)
	assert.False(t, known)
	assert.Zero(t, mode)
	mode, known = direntType(unix.DT_LNK)
	assert.True(t, known)
	assert.Equal(t, os.ModeSymlink, mode)

	root := t.TempDir()
	mkdir(t, root, "d")
	mode, known = statType(openDir(t, root), "d")
	assert.True(t, known, "DT_UNKNOWN is resolved with fstatat")
	assert.Equal(t, os.ModeDir, mode)
	_, known = statType(openDir(t, root), "missing")
	assert.False(t, known)
}

func TestNeutralizeTooDeepForGit(t *testing.T) {
	root := t.TempDir()
	// Built relative to descriptors as the guest can: 2 bytes per level.
	deep := mkdirDeep(t, root, "a", MaxDirPath/2+10)
	require.GreaterOrEqual(t, len(deep), MaxDirPath)
	within := deep[:MaxDirPath-len("/.git.kastl-blocked")-2]
	within = within[:strings.LastIndexByte(within, '/')]
	require.NoError(t, unix.Mkdirat(openDirAt(t, root, within), ".git", 0o755))
	require.NoError(t, unix.Mkdirat(openDirAt(t, root, deep), ".git", 0o755))

	found, err := Find(root)
	require.NoError(t, err)
	assert.Equal(t, within+"/.git", found, "the one Git can reach")

	result, err := openGuard(t, root).Neutralize(context.Background(), "")
	require.NoError(t, err)
	assert.Empty(t, result.Problems, "not a problem: Git cannot use it either")
	assert.Equal(t, []Finding{{Path: within + "/.git", Blocked: within + "/.git.kastl-blocked"}}, result.Findings)
	assert.Equal(t, 1, result.TooDeep)

	result, err = openGuard(t, root).Neutralize(context.Background(), deep)
	require.NoError(t, err)
	assert.Empty(t, result.Findings)
	assert.Equal(t, 1, result.TooDeep, "a deep start is not checked either")
}

func TestNeutralizeDeepCombIsFast(t *testing.T) {
	root := t.TempDir()
	// The deepest tree Git can use, with a sibling at every level: the walk returns to
	// every level after the deepest one, beyond the descriptors it holds.
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	levels := (MaxDirPath - len("/.git.kastl-blocked")) / 2
	for range levels {
		require.NoError(t, unix.Mkdirat(fd, "a", 0o755))
		require.NoError(t, unix.Mkdirat(fd, "b", 0o755))
		next, err := unix.Openat(fd, "a", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))
		fd = next
	}
	require.NoError(t, unix.Mkdirat(fd, ".git", 0o755))
	require.NoError(t, unix.Close(fd))
	// A repository in a sibling the walk visits last, after all the deep levels.
	mkdir(t, root, "b/.git")

	guard := openGuard(t, root)
	before := openDescriptors(t)
	start := time.Now()
	result, err := guard.Neutralize(context.Background(), "")
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Empty(t, result.Problems)
	assert.Len(t, result.Findings, 2)
	assert.Contains(t, result.Findings, Finding{Path: "b/.git", Blocked: "b/.git.kastl-blocked"})
	assert.Zero(t, result.TooDeep)
	assert.Equal(t, before, openDescriptors(t), "no descriptor left open")
}

func TestWalkerBoundsDescriptors(t *testing.T) {
	root := t.TempDir()
	const depth = 3 * maxHeldDirs
	deep := mkdirDeep(t, root, "d", depth)
	rootFD := openDir(t, root)

	// pushChain returns a walker with the stack of the whole chain.
	pushChain := func(t *testing.T) *walker {
		t.Helper()
		w := newWalker(context.Background(), rootFD, os.Getuid(), true, true)
		t.Cleanup(w.closeAll)
		fd, err := w.openStart("")
		require.NoError(t, err)
		w.frames = append(w.frames, frame{name: "", fd: fd})
		for i := 1; i <= depth; i++ {
			parentFD, err := w.reopen(len(w.frames) - 1)
			require.NoError(t, err)
			child, err := openat2Beneath(parentFD, "d", unix.O_RDONLY)
			require.NoError(t, err)
			w.push(frame{name: "d", fd: child, relLen: 2*i - 1})
			assert.LessOrEqual(t, heldDescriptors(w), maxHeldDirs)
		}
		return w
	}
	// popToClosed pops frames until the top one was closed for the bound.
	popToClosed := func(w *walker) int {
		for w.frames[len(w.frames)-1].fd >= 0 {
			w.pop()
		}
		return len(w.frames) - 1
	}

	w := pushChain(t)
	assert.Equal(t, deep, w.relOf(depth))
	assert.GreaterOrEqual(t, w.frames[0].fd, 0, "the first frame is always held")

	// Back at a level whose descriptor was closed: it is opened again, with the levels
	// below it, and names the same directory.
	top := popToClosed(w)
	require.Greater(t, top, maxHeldDirs/2)
	fd, err := w.reopen(top)
	require.NoError(t, err)
	var got, want unix.Stat_t
	require.NoError(t, unix.Fstat(fd, &got))
	require.NoError(t, unix.Stat(filepath.Join(root, w.relOf(top)), &want))
	assert.Equal(t, want.Ino, got.Ino)
	assert.GreaterOrEqual(t, w.frames[top-1].fd, 0, "the level below is held as well")
	assert.LessOrEqual(t, heldDescriptors(w), maxHeldDirs)

	// A level that vanished cannot be opened again.
	w = pushChain(t)
	top = popToClosed(w)
	require.NoError(t, os.Rename(filepath.Join(root, "d", "d"), filepath.Join(root, "moved")))
	_, err = w.reopen(top)
	assert.ErrorIs(t, err, unix.ENOENT)
	for _, f := range w.frames[1:] {
		assert.Less(t, f.fd, 0, "nothing half opened")
	}
}

// heldDescriptors returns the open descriptors of the walker's frames.
func heldDescriptors(w *walker) int {
	held := 0
	for _, f := range w.frames {
		if f.fd >= 0 {
			held++
		}
	}
	return held
}

// openDescriptors returns the number of open descriptors of the process.
func openDescriptors(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	return len(entries)
}

func TestNeutralizeStopsWithContext(t *testing.T) {
	root := t.TempDir()
	mkdir(t, root, "a/b/.git")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, err := openGuard(t, root).Neutralize(ctx, "")
	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, result.Findings, "stopped before the subdirectories")
	assert.DirExists(t, filepath.Join(root, "a", "b", ".git"))
}

// openDir opens root as O_PATH, closed with the test.
func openDir(t *testing.T, root string) int {
	t.Helper()
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

// openDirAt opens the directory rel below root (also longer than PATH_MAX) as O_PATH,
// closed with the test.
func openDirAt(t *testing.T, root, rel string) int {
	t.Helper()
	fd := openDir(t, root)
	for _, part := range strings.Split(rel, "/") {
		next, err := unix.Openat(fd, part, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = unix.Close(next) })
		fd = next
	}
	return fd
}

func TestWalkFailures(t *testing.T) {
	w := walker{rename: true}
	failure := fmt.Errorf("open: %w", unix.ENAMETOOLONG)
	assert.NoError(t, w.failure("a/b", failure), "below the root: a problem, the walk goes on")
	assert.Equal(t, []Problem{{Path: "a/b", Err: failure}}, w.result.Problems)
	err := w.failure("", failure)
	assert.ErrorIs(t, err, unix.ENAMETOOLONG, "the root itself ends the walk")
}

// submountChildEnv marks the test process run by TestSubmounts in its own namespaces.
const submountChildEnv = "GITGUARD_TEST_SUBMOUNT_ROOT"

func TestSubmounts(t *testing.T) {
	root := os.Getenv(submountChildEnv)
	if root == "" {
		_, err := exec.LookPath("unshare")
		if err != nil {
			t.Skip("unshare not installed")
		}
		root = t.TempDir()
		mkdir(t, root, "sub")
		// A mount of the host inside the share: mounting needs namespaces of its own.
		cmd := exec.Command("unshare", "--user", "--map-root-user", "--mount", "--propagation", "private",
			os.Args[0], "-test.run=^TestSubmounts$", "-test.v")
		cmd.Env = append(os.Environ(), submountChildEnv+"="+root)
		out, err := cmd.CombinedOutput()
		if err != nil && strings.Contains(string(out), "unshare failed") {
			t.Skipf("no user namespaces: %s", out)
		}
		require.NoError(t, err, string(out))
		assert.Contains(t, string(out), "--- PASS: TestSubmounts")
		return
	}

	require.NoError(t, unix.Mount("tmpfs", filepath.Join(root, "sub"), "tmpfs", 0, ""))
	mkdir(t, root, "sub/x/.git")
	// virtiofsd serves the mount to the VM, which can write into it: checked like the rest.
	found, err := Find(root)
	require.NoError(t, err)
	assert.Equal(t, "sub/x/.git", found)
	findings, err := neutralize(t, root, "")
	require.NoError(t, err)
	assert.Equal(t, []Finding{{Path: "sub/x/.git", Blocked: "sub/x/.git.kastl-blocked"}}, findings)
}
