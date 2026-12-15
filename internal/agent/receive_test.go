package agent

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/filecopy"
)

// transfer returns a transfer of the header and an archive of the given entries; content
// is the body of regular files.
func transfer(t *testing.T, h filecopy.Header, entries ...tar.Header) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, filecopy.WriteHeader(&buf, h))
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		body := e.Linkname
		if e.Typeflag == tar.TypeReg {
			e.Linkname = ""
			e.Size = int64(len(body))
		}
		require.NoError(t, tw.WriteHeader(&e))
		if e.Typeflag == tar.TypeReg {
			_, err := tw.Write([]byte(body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, filecopy.WriteTrailer(&buf))
	return &buf
}

// file is an archive entry of a regular file (content in Linkname, see transfer).
func file(name, content string, mode int64) tar.Header {
	return tar.Header{Typeflag: tar.TypeReg, Name: name, Linkname: content, Mode: mode, ModTime: time.Unix(1700000000, 0)}
}

func dir(name string, mode int64) tar.Header {
	return tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: mode, ModTime: time.Unix(1700000000, 0)}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func TestReceiveIntoDirectory(t *testing.T) {
	dest := t.TempDir()
	in := transfer(t, filecopy.Header{Dest: dest},
		dir("src", 0o750),
		file("src/a.txt", "a", 0o640),
		dir("src/ro", 0o555),
		file("src/ro/b.txt", "b", 0o444),
		tar.Header{Typeflag: tar.TypeSymlink, Name: "src/link", Linkname: "a.txt"},
	)
	var errOut bytes.Buffer
	require.Equal(t, 0, Receive(in, &errOut), errOut.String())

	assert.Equal(t, "a", readFile(t, filepath.Join(dest, "src", "a.txt")))
	assert.Equal(t, "b", readFile(t, filepath.Join(dest, "src", "ro", "b.txt")))
	link, err := os.Readlink(filepath.Join(dest, "src", "link"))
	require.NoError(t, err)
	assert.Equal(t, "a.txt", link)

	modes := map[string]os.FileMode{"src": 0o750, "src/a.txt": 0o640, "src/ro": 0o555, "src/ro/b.txt": 0o444}
	for name, mode := range modes {
		info, err := os.Stat(filepath.Join(dest, name))
		require.NoError(t, err)
		assert.Equal(t, mode, info.Mode().Perm(), name)
		assert.Equal(t, int64(1700000000), info.ModTime().Unix(), name)
	}
	require.NoError(t, os.Chmod(filepath.Join(dest, "src", "ro"), 0o755)) // Let TempDir clean up.
}

func TestReceiveRename(t *testing.T) {
	base := t.TempDir()

	// A single file becomes the destination; missing parents are created.
	dest := filepath.Join(base, "new", "name.txt")
	require.Equal(t, 0, Receive(transfer(t, filecopy.Header{Dest: dest}, file("orig.txt", "x", 0o644)), &bytes.Buffer{}))
	assert.Equal(t, "x", readFile(t, dest))

	// A single directory too.
	dest = filepath.Join(base, "tree")
	require.Equal(t, 0, Receive(transfer(t, filecopy.Header{Dest: dest}, dir("src", 0o755), file("src/f", "y", 0o644)), &bytes.Buffer{}))
	assert.Equal(t, "y", readFile(t, filepath.Join(dest, "f")))

	// With a trailing slash (DirDest) or several sources a missing destination is a directory.
	dest = filepath.Join(base, "dir")
	require.Equal(t, 0, Receive(transfer(t, filecopy.Header{Dest: dest, DirDest: true}, file("orig.txt", "z", 0o644)), &bytes.Buffer{}))
	assert.Equal(t, "z", readFile(t, filepath.Join(dest, "orig.txt")))
}

func TestReceiveOverwrite(t *testing.T) {
	dest := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o644))
	require.NoError(t, os.Symlink(victim, filepath.Join(dest, "link.txt")))
	require.NoError(t, os.WriteFile(filepath.Join(dest, "ro.txt"), []byte("old"), 0o444))
	require.NoError(t, os.Mkdir(filepath.Join(dest, "keep"), 0o711))

	in := transfer(t, filecopy.Header{Dest: dest, Multiple: true},
		file("link.txt", "new", 0o644),
		file("ro.txt", "new", 0o644),
		dir("keep", 0o755),
	)
	require.Equal(t, 0, Receive(in, &bytes.Buffer{}))

	// The symlink is replaced, not written through.
	assert.Equal(t, "keep", readFile(t, victim))
	assert.Equal(t, "new", readFile(t, filepath.Join(dest, "link.txt")))
	assert.Equal(t, "new", readFile(t, filepath.Join(dest, "ro.txt")))
	// An existing directory keeps its mode, like cp.
	info, err := os.Stat(filepath.Join(dest, "keep"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o711), info.Mode().Perm())
}

func TestReceiveRefusals(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	existingFile := filepath.Join(base, "file")
	require.NoError(t, os.WriteFile(existingFile, nil, 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(base, "d"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(base, "d", "sub"), 0o755))

	tests := []struct {
		name    string
		header  filecopy.Header
		entries []tar.Header
		want    string
	}{
		{"relative destination", filecopy.Header{Dest: "rel"}, nil, "not an absolute clean path"},
		{"unclean destination", filecopy.Header{Dest: base + "/x/../y"}, nil, "not an absolute clean path"},
		{"relative repository", filecopy.Header{Dest: base, Repo: "repo"}, nil, "not an absolute clean path"},
		{"absolute name", filecopy.Header{Dest: base}, []tar.Header{file("/etc/passwd", "x", 0o644)}, "not a clean relative path"},
		{"dot dot", filecopy.Header{Dest: base}, []tar.Header{file("../escape", "x", 0o644)}, "not a clean relative path"},
		{"inner dot dot", filecopy.Header{Dest: base}, []tar.Header{file("a/../../escape", "x", 0o644)}, "not a clean relative path"},
		{"dot", filecopy.Header{Dest: base}, []tar.Header{dir(".", 0o755)}, "not a clean relative path"},
		{"destination in .git", filecopy.Header{Dest: repo + "/.git/hooks", Repo: repo}, nil, "repository's .git"},
		{"destination .GIT", filecopy.Header{Dest: repo + "/.GIT", Repo: repo}, nil, "repository's .git"},
		{"entry into .git", filecopy.Header{Dest: repo, Repo: repo}, []tar.Header{dir(".git", 0o755)}, "repository's .git"},
		{"several sources into a file", filecopy.Header{Dest: existingFile, Multiple: true}, nil, "is not a directory"},
		{"directory over a file", filecopy.Header{Dest: base}, []tar.Header{dir("file", 0o755)}, "cannot overwrite"},
		{"file over a directory", filecopy.Header{Dest: filepath.Join(base, "d")}, []tar.Header{file("sub", "x", 0o644)}, "cannot overwrite the directory"},
		{"hard link", filecopy.Header{Dest: base}, []tar.Header{{Typeflag: tar.TypeLink, Name: "h", Linkname: "file"}}, "unsupported type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var errOut bytes.Buffer
			assert.Equal(t, 1, Receive(transfer(t, tt.header, tt.entries...), &errOut))
			assert.Contains(t, errOut.String(), tt.want)
			assert.Contains(t, errOut.String(), "kastl-agent receive: ")
		})
	}
	assert.NoFileExists(t, filepath.Join(filepath.Dir(base), "escape"))

	// A transfer the host aborted fails, also when it ends between two entries, which
	// archive/tar alone accepts as a complete archive.
	full := transfer(t, filecopy.Header{Dest: base}, file("t.txt", "0123456789", 0o644))
	trailerLen := len("KASTLCP-END")
	for name, cut := range map[string]int{
		"inside an entry":     1100 + trailerLen,
		"between two entries": 1024 + trailerLen,
		"before the trailer":  trailerLen,
		"inside the trailer":  1,
	} {
		var errOut bytes.Buffer
		truncated := bytes.NewReader(full.Bytes()[:full.Len()-cut])
		assert.Equal(t, 1, Receive(truncated, &errOut), name)
		assert.NotEmpty(t, errOut.String(), name)
	}
	assert.Equal(t, 0, Receive(bytes.NewReader(full.Bytes()), &bytes.Buffer{}))
	// Anything but a transfer is refused.
	assert.Equal(t, 1, Receive(bytes.NewReader([]byte("hello")), &bytes.Buffer{}))
}

func TestReceiveWrittenByHost(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "sub", "f.txt"), []byte("content"), 0o640))
	require.NoError(t, os.Symlink("sub/f.txt", filepath.Join(src, "link")))

	var buf bytes.Buffer
	dest := t.TempDir()
	require.NoError(t, filecopy.WriteHeader(&buf, filecopy.Header{Dest: dest}))
	_, err := filecopy.Write(&buf, []filecopy.Source{{Path: src, Name: "copy"}}, filecopy.Options{})
	require.NoError(t, err)

	var errOut bytes.Buffer
	require.Equal(t, 0, Receive(&buf, &errOut), errOut.String())
	assert.Equal(t, "content", readFile(t, filepath.Join(dest, "copy", "link")))
	assert.Zero(t, buf.Len(), "the whole transfer is read")
}
