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

// lfsObjectPath returns where git-lfs stores content in the repository at dir.
func lfsObjectPath(dir string, content []byte) string {
	sum := sha256.Sum256(content)
	oid := hex.EncodeToString(sum[:])
	return filepath.Join(dir, ".git", "lfs", "objects", oid[0:2], oid[2:4], oid)
}

// newLFSSync returns a host repository tracking *.bin with LFS, with the given files
// committed (one commit per version), pushed to a local guest repository, and the guest
// repository's path. Skips the test without git-lfs.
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
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
	for i, content := range versions {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), content, 0o644))
		gitIn(t, dir, "add", name)
		gitIn(t, dir, "commit", "-q", "-m", fmt.Sprintf("%s version %d", name, i+1))
	}
}

// lfsContent returns file content large enough to be stored as an LFS object.
func lfsContent(name string) []byte {
	return bytes.Repeat([]byte(name+" "), 200)
}

func TestFetchDownloadsLFSOfIntermediateCommits(t *testing.T) {
	repo, guestPath := newLFSSync(t, nil)
	first, second, third := lfsContent("first"), lfsContent("second"), lfsContent("third")
	commitVersions(t, guestPath, "x.bin", first, second)
	gitIn(t, guestPath, "checkout", "-q", "-b", "side")
	commitVersions(t, guestPath, "y.bin", third, []byte("tip of side\n"))
	gitIn(t, guestPath, "checkout", "-q", "main")

	require.NoError(t, repo.Fetch(context.Background()))
	for _, content := range [][]byte{first, second, third} {
		assert.FileExists(t, lfsObjectPath(repo.Dir, content), "objects of commits below the branch tips are fetched")
	}
}

func TestFetchLFSOfUnchangedTipFile(t *testing.T) {
	kept := lfsContent("kept")
	repo, guestPath := newLFSSync(t, map[string][][]byte{"kept.bin": {kept}})
	// The host lacks the object of a file the VM tip has unchanged (on a host branch).
	require.NoError(t, os.Remove(lfsObjectPath(repo.Dir, kept)))
	commitVersions(t, guestPath, "other.txt", []byte("other\n"))

	require.NoError(t, repo.Fetch(context.Background()))
	assert.FileExists(t, lfsObjectPath(repo.Dir, kept), "objects at the tips are fetched as before")
}

func TestFetchSkipsLFSOfOldHistory(t *testing.T) {
	old := lfsContent("old")
	repo, guestPath := newLFSSync(t, map[string][][]byte{"old.bin": {old, []byte("current\n")}})
	// Like a clone: neither side has the objects of old commits.
	require.NoError(t, os.Remove(lfsObjectPath(repo.Dir, old)))
	require.NoError(t, os.Remove(lfsObjectPath(guestPath, old)))
	added := lfsContent("new")
	commitVersions(t, guestPath, "x.bin", added)

	require.NoError(t, repo.Fetch(context.Background()), "objects of old commits missing in the VM are not requested")
	assert.FileExists(t, lfsObjectPath(repo.Dir, added))
	assert.NoFileExists(t, lfsObjectPath(repo.Dir, old))
}

func TestFetchLFSHonorsFetchFilters(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		value   string
		fetched []string
		skipped []string
	}{
		{name: "include", key: "lfs.fetchinclude", value: "assets/**",
			fetched: []string{"assets 1", "assets 2"}, skipped: []string{"top 1", "top 2"}},
		{name: "exclude", key: "lfs.fetchexclude", value: "assets/**",
			fetched: []string{"top 1", "top 2"}, skipped: []string{"assets 1", "assets 2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, guestPath := newLFSSync(t, nil)
			gitIn(t, repo.Dir, "config", tt.key, tt.value)
			commitVersions(t, guestPath, "assets/a.bin", lfsContent("assets 1"), lfsContent("assets 2"))
			commitVersions(t, guestPath, "top.bin", lfsContent("top 1"), lfsContent("top 2"))

			require.NoError(t, repo.Fetch(context.Background()))
			for _, name := range tt.fetched {
				assert.FileExists(t, lfsObjectPath(repo.Dir, lfsContent(name)))
			}
			for _, name := range tt.skipped {
				assert.NoFileExists(t, lfsObjectPath(repo.Dir, lfsContent(name)))
			}
		})
	}
}

func TestFetchLFSFileBecomesDirectory(t *testing.T) {
	repo, guestPath := newLFSSync(t, nil)
	asFile, inDir := lfsContent("as file"), lfsContent("in directory")
	commitVersions(t, guestPath, "d.bin", asFile)
	gitIn(t, guestPath, "rm", "-q", "d.bin")
	commitVersions(t, guestPath, "d.bin/inner.bin", inDir)

	require.NoError(t, repo.Fetch(context.Background()))
	assert.FileExists(t, lfsObjectPath(repo.Dir, asFile))
	assert.FileExists(t, lfsObjectPath(repo.Dir, inDir))
}

func TestFetchLFSUnusualPaths(t *testing.T) {
	repo, guestPath := newLFSSync(t, nil)
	name := "dir with space/new\nline\ttab ü.bin"
	content := lfsContent("unusual")
	commitVersions(t, guestPath, name, content, []byte("tip\n"))

	require.NoError(t, repo.Fetch(context.Background()))
	assert.FileExists(t, lfsObjectPath(repo.Dir, content))
}

func TestLFSPointerFilesSkipsOtherFiles(t *testing.T) {
	repo, guestPath := newLFSSync(t, nil)
	commitVersions(t, guestPath, "small.txt", []byte("not a pointer\n"))
	commitVersions(t, guestPath, "x.bin", lfsContent("x"))
	gitIn(t, repo.Dir, "fetch", "-q", RemoteName)

	files, err := repo.lfsPointerFiles(context.Background(), []string{RemoteRef("main")})
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "x.bin", files[0].Path)
}

func TestFetchFailsOnMissingLFSObject(t *testing.T) {
	repo, guestPath := newLFSSync(t, nil)
	lost := lfsContent("lost")
	commitVersions(t, guestPath, "x.bin", lost, []byte("tip\n"))
	require.NoError(t, os.Remove(lfsObjectPath(guestPath, lost)))

	err := repo.Fetch(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetch LFS objects from vm")
}

func TestLFSLayers(t *testing.T) {
	file := func(path, blob string) lfsFile { return lfsFile{Path: path, Blob: blob} }
	tests := []struct {
		name  string
		files []lfsFile
		want  [][]lfsFile
	}{
		{name: "none", want: [][]lfsFile{}},
		{
			name:  "distinct paths share a tree",
			files: []lfsFile{file("a", "1"), file("b/c", "2")},
			want:  [][]lfsFile{{file("a", "1"), file("b/c", "2")}},
		},
		{
			name:  "versions of a path",
			files: []lfsFile{file("a", "1"), file("a", "2"), file("a", "3"), file("b", "4")},
			want:  [][]lfsFile{{file("a", "1"), file("b", "4")}, {file("a", "2")}, {file("a", "3")}},
		},
		{
			name:  "file then directory",
			files: []lfsFile{file("d", "1"), file("d/x", "2"), file("e/x", "3")},
			want:  [][]lfsFile{{file("d", "1"), file("e/x", "3")}, {file("d/x", "2")}},
		},
		{
			name:  "directory then file",
			files: []lfsFile{file("d/x/y", "1"), file("d/x", "2"), file("dx", "3")},
			want:  [][]lfsFile{{file("d/x/y", "1"), file("dx", "3")}, {file("d/x", "2")}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, lfsLayers(tt.files))
		})
	}
}

func TestParseRawLog(t *testing.T) {
	const (
		zero = "0000000000000000000000000000000000000000"
		a    = "1111111111111111111111111111111111111111"
		b    = "2222222222222222222222222222222222222222"
	)
	out := ":000000 100644 " + zero + " " + a + " A\x00added\x00" +
		":100644 100755 " + a + " " + b + " M\x00exec\x00" +
		"\n:100644 000000 " + a + " " + zero + " D\x00deleted\x00" +
		":100644 120000 " + a + " " + b + " T\x00now a link\x00" +
		":000000 160000 " + zero + " " + b + " A\x00submodule\x00" +
		":000000 100644 " + zero + " " + b + " A\x00:colon\nname\x00"
	assert.Equal(t, []lfsFile{
		{Path: "added", Blob: a},
		{Path: "exec", Blob: b},
		{Path: ":colon\nname", Blob: b},
	}, parseRawLog(out))
	assert.Empty(t, parseRawLog(""))
	assert.Empty(t, parseRawLog(":100644 100644 "+a+" "+b+" M"), "a header without path is ignored")
}

func TestParseLsTree(t *testing.T) {
	const a = "1111111111111111111111111111111111111111"
	out := "100644 blob " + a + "\tfile\x00" +
		"100755 blob " + a + "\tdir/exec utable\x00" +
		"120000 blob " + a + "\tlink\x00" +
		"160000 commit " + a + "\tsubmodule\x00" +
		"100644 blob " + a + "\twith\ttab\x00"
	assert.Equal(t, []lfsFile{
		{Path: "file", Blob: a},
		{Path: "dir/exec utable", Blob: a},
		{Path: "with\ttab", Blob: a},
	}, parseLsTree(out))
}

func TestFetchLFSOfMergeResolution(t *testing.T) {
	repo, guestPath := newLFSSync(t, nil)
	gitIn(t, guestPath, "checkout", "-q", "-b", "side")
	commitVersions(t, guestPath, "x.bin", lfsContent("side"))
	gitIn(t, guestPath, "checkout", "-q", "main")
	commitVersions(t, guestPath, "x.bin", lfsContent("main"))
	cmd := exec.Command("git", "-C", guestPath, "merge", "-q", "side")
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	_ = cmd.Run() // Conflicts on purpose: the merge commit gets its own version.
	resolved := lfsContent("resolved")
	require.NoError(t, os.WriteFile(filepath.Join(guestPath, "x.bin"), resolved, 0o644))
	gitIn(t, guestPath, "add", "x.bin")
	gitIn(t, guestPath, "commit", "-q", "-m", "merge side")
	commitVersions(t, guestPath, "x.bin", []byte("tip\n"))

	require.NoError(t, repo.Fetch(context.Background()))
	for _, name := range []string{"side", "main", "resolved"} {
		assert.FileExists(t, lfsObjectPath(repo.Dir, lfsContent(name)))
	}
}

func TestFetchLFSSkipsPresentObjects(t *testing.T) {
	repo, guestPath := newLFSSync(t, nil)
	for i := range 5 {
		commitVersions(t, guestPath, "x.bin", lfsContent(fmt.Sprint("version ", i)))
	}
	var output bytes.Buffer
	repo.Output = &output
	require.NoError(t, repo.Fetch(context.Background()))
	assert.Equal(t, 5, strings.Count(output.String(), "Fetching reference"), "one tree per version of x.bin")

	output.Reset()
	require.NoError(t, repo.Fetch(context.Background()))
	assert.NotContains(t, output.String(), "Fetching reference", "git-lfs is not called when nothing is missing")
}

func TestLFSPointerOID(t *testing.T) {
	const oid = "4d7a214614ab2935c943f9e0ff69d22eadbb8f32b1258daaa5e2ca24d17e2393"
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "pointer", content: "version https://git-lfs.github.com/spec/v1\noid sha256:" + oid + "\nsize 12345\n", want: oid},
		{name: "legacy", content: "version https://hawser.github.com/spec/v1\noid sha256:" + oid + "\nsize 1\n", want: oid},
		{name: "no pointer", content: "hello\n"},
		{name: "longer version", content: "version https://git-lfs.github.com/spec/v10\noid sha256:" + oid + "\n"},
		{name: "no oid", content: "version https://git-lfs.github.com/spec/v1\nsize 1\n"},
		{name: "path in oid", content: "version https://git-lfs.github.com/spec/v1\noid sha256:../../../../../../etc/passwd\n"},
		{name: "upper case", content: "version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.ToUpper(oid) + "\n"},
		{name: "short", content: "version https://git-lfs.github.com/spec/v1\noid sha256:" + oid[:63] + "\n"},
		{name: "other hash", content: "version https://git-lfs.github.com/spec/v1\noid sha512:" + oid + oid + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := lfsPointerOID(tt.content)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want != "", ok)
		})
	}
}
