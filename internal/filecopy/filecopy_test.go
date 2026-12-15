package filecopy

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHeaderRoundTrip(t *testing.T) {
	tests := []Header{
		{Dest: "/home/dev/src/p/x", Repo: "/home/dev/src/p"},
		{Dest: "/tmp/a b\nc", Multiple: true},
		{Dest: "/d", Repo: "/r", DirDest: true, Multiple: true},
	}
	for _, h := range tests {
		var buf bytes.Buffer
		require.NoError(t, WriteHeader(&buf, h))
		buf.WriteString("rest")
		got, err := ReadHeader(&buf)
		require.NoError(t, err)
		assert.Equal(t, h, got)
		assert.Equal(t, "rest", buf.String(), "the reader stops at the archive")
	}
}

func TestReadHeaderErrors(t *testing.T) {
	valid := func() []byte {
		var buf bytes.Buffer
		require.NoError(t, WriteHeader(&buf, Header{Dest: "/d"}))
		return buf.Bytes()
	}
	long := append([]byte(magic), 0, 0, 0x10, 0x01) // 4097 bytes
	tests := []struct {
		name string
		data []byte
		want string
	}{
		{"empty", nil, "EOF"},
		{"wrong magic", []byte("KASTLCP9xxxxxxxxx"), "not a kastl cp transfer"},
		{"field too long", long, "exceeds 4096"},
		{"truncated", valid()[:len(valid())-1], "EOF"},
		{"unknown flag", append(valid()[:len(valid())-1], 0x80), "unknown flags"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ReadHeader(bytes.NewReader(tt.data))
			assert.ErrorContains(t, err, tt.want)
		})
	}

	err := WriteHeader(io.Discard, Header{Dest: "/" + strings.Repeat("a", maxFieldLength)})
	assert.ErrorContains(t, err, "path too long")
}

func TestSourceName(t *testing.T) {
	name, err := SourceName("some/dir/")
	require.NoError(t, err)
	assert.Equal(t, "dir", name)

	for _, arg := range []string{"/", "/.."} {
		_, err = SourceName(arg)
		assert.ErrorContains(t, err, "has no name", arg)
	}
}

// entry is an archived entry as the tests compare it.
type entry struct {
	Type     byte
	Mode     int64
	Linkname string
	Content  string
}

// archive writes the sources with opts and returns the entries by name and the notes.
func archive(t *testing.T, sources []Source, opts Options) (map[string]entry, Stats, string) {
	t.Helper()
	var notes, buf bytes.Buffer
	opts.Notes = &notes
	stats, err := Write(&buf, sources, opts)
	require.NoError(t, err)

	entries := map[string]entry{}
	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		content, err := io.ReadAll(tr)
		require.NoError(t, err)
		assert.Zero(t, hdr.Uid)
		assert.Empty(t, hdr.Uname)
		entries[hdr.Name] = entry{Type: hdr.Typeflag, Mode: hdr.Mode, Linkname: hdr.Linkname, Content: string(content)}
	}
	return entries, stats, notes.String()
}

// tree creates a source tree:
//
//	src/a.txt (0644, setuid), src/sub/b.txt (0600), src/sub (0750),
//	src/in -> sub/b.txt, src/out -> <outside>/o.txt, src/loop -> ., src/fifo
func tree(t *testing.T) (src, outside string) {
	t.Helper()
	base := t.TempDir()
	src = filepath.Join(base, "src")
	outside = filepath.Join(base, "outside")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "sub"), 0o750))
	require.NoError(t, os.Chmod(filepath.Join(src, "sub"), 0o750))
	require.NoError(t, os.Chmod(src, 0o755))
	require.NoError(t, os.MkdirAll(outside, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o644))
	require.NoError(t, os.Chmod(filepath.Join(src, "a.txt"), 0o644|os.ModeSetuid))
	require.NoError(t, os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte("bb"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "o.txt"), []byte("secret"), 0o644))
	require.NoError(t, os.Symlink("sub/b.txt", filepath.Join(src, "in")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "o.txt"), filepath.Join(src, "out")))
	require.NoError(t, os.Symlink(".", filepath.Join(src, "loop")))
	require.NoError(t, syscall.Mkfifo(filepath.Join(src, "fifo"), 0o644))
	return src, outside
}

func TestWrite(t *testing.T) {
	src, outside := tree(t)
	entries, stats, notes := archive(t, []Source{{Path: src, Name: "copy"}}, Options{})

	assert.Equal(t, map[string]entry{
		"copy":           {Type: tar.TypeDir, Mode: 0o755},
		"copy/a.txt":     {Type: tar.TypeReg, Mode: 0o644, Content: "a"},
		"copy/in":        {Type: tar.TypeSymlink, Mode: 0o777, Linkname: "sub/b.txt"},
		"copy/loop":      {Type: tar.TypeSymlink, Mode: 0o777, Linkname: "."},
		"copy/out":       {Type: tar.TypeSymlink, Mode: 0o777, Linkname: filepath.Join(outside, "o.txt")},
		"copy/sub":       {Type: tar.TypeDir, Mode: 0o750},
		"copy/sub/b.txt": {Type: tar.TypeReg, Mode: 0o600, Content: "bb"},
	}, entries)
	assert.Equal(t, Stats{Files: 2, Dirs: 2, Links: 3, Bytes: 3, Skipped: 1}, stats)
	assert.Contains(t, notes, "fifo")
	assert.Contains(t, notes, "not a regular file")
}

func TestWriteFollowLinks(t *testing.T) {
	src, outside := tree(t)
	entries, stats, notes := archive(t, []Source{{Path: src, Name: "src"}}, Options{FollowLinks: true})

	// Inside the tree: the target's content under the link's name.
	assert.Equal(t, entry{Type: tar.TypeReg, Mode: 0o600, Content: "bb"}, entries["src/in"])
	// Outside: kept as a link, never the content.
	assert.Equal(t, entry{Type: tar.TypeSymlink, Mode: 0o777, Linkname: filepath.Join(outside, "o.txt")}, entries["src/out"])
	assert.Contains(t, notes, "kept")
	for _, e := range entries {
		assert.NotEqual(t, "secret", e.Content)
	}
	// A link to an ancestor is skipped instead of looping.
	assert.NotContains(t, entries, "src/loop")
	assert.Contains(t, notes, "loops back")
	assert.Equal(t, 1, stats.Links)
	assert.Equal(t, 2, stats.Skipped) // The FIFO and the loop.
}

func TestWriteSingleFile(t *testing.T) {
	src, _ := tree(t)
	entries, stats, _ := archive(t, []Source{{Path: filepath.Join(src, "sub", "b.txt"), Name: "b.txt"}}, Options{})
	assert.Equal(t, map[string]entry{"b.txt": {Type: tar.TypeReg, Mode: 0o600, Content: "bb"}}, entries)
	assert.Equal(t, Stats{Files: 1, Bytes: 2}, stats)
}

func TestWriteKastlDir(t *testing.T) {
	src, _ := tree(t)
	opts := Options{KastlDirs: []string{filepath.Join(src, "sub"), filepath.Join(src, "missing")}}

	_, err := Scan([]Source{{Path: src, Name: "src"}}, opts)
	assert.ErrorContains(t, err, "is kastl's own directory")
	_, err = Write(io.Discard, []Source{{Path: src, Name: "src"}}, opts)
	assert.ErrorContains(t, err, "is kastl's own directory")

	// Compared by identity: kastl's directory named through a symlink is recognized too.
	other := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(src, "sub"), filepath.Join(other, "alias")))
	_, err = Scan([]Source{{Path: src, Name: "src"}}, Options{KastlDirs: []string{filepath.Join(other, "alias")}})
	assert.ErrorContains(t, err, "is kastl's own directory")
}

func TestWriteErrors(t *testing.T) {
	src, _ := tree(t)
	for _, name := range []string{"", ".", "..", "a/b"} {
		_, err := Scan([]Source{{Path: src, Name: name}}, Options{})
		assert.ErrorContains(t, err, "invalid name", name)
	}
	_, err := Scan([]Source{{Path: filepath.Join(src, "missing"), Name: "missing"}}, Options{})
	assert.ErrorContains(t, err, "no such file")
}

func TestScanUnreadable(t *testing.T) {
	src, _ := tree(t)
	unreadable := filepath.Join(src, "sub", "b.txt")
	require.NoError(t, os.Chmod(unreadable, 0o000))
	f, err := os.Open(unreadable)
	if err == nil {
		_ = f.Close() // Only probed.
		t.Skip("running as root: permissions are not enforced")
	}

	// Scan opens every file, so an unreadable one fails before anything reaches the VM.
	_, err = Scan([]Source{{Path: src, Name: "src"}}, Options{})
	assert.ErrorContains(t, err, "permission denied")
}

// A source that is a symlink itself is archived as a link: the caller resolves it if its
// target is meant.
func TestWriteSourceLink(t *testing.T) {
	src, outside := tree(t)
	for _, follow := range []bool{false, true} {
		entries, stats, _ := archive(t, []Source{
			{Path: filepath.Join(src, "out"), Name: "out"},
			{Path: filepath.Join(src, "loop"), Name: "dir"},
		}, Options{FollowLinks: follow})
		assert.Equal(t, map[string]entry{
			"out": {Type: tar.TypeSymlink, Mode: 0o777, Linkname: filepath.Join(outside, "o.txt")},
			"dir": {Type: tar.TypeSymlink, Mode: 0o777, Linkname: "."},
		}, entries)
		assert.Equal(t, Stats{Links: 2}, stats)
	}
}

// The source may be a folder a VM writes to: an entry replaced by a symlink after it was
// listed never leads the walk to another file.
func TestWalkStaysInSource(t *testing.T) {
	src, outside := tree(t)
	sub := filepath.Join(src, "sub")
	require.NoError(t, os.Mkdir(filepath.Join(src, "other"), 0o755))
	root, err := os.OpenRoot(src)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	w := walker{stats: &Stats{}, root: src, fs: root}

	listed, err := os.Lstat(sub)
	require.NoError(t, err)
	names, err := w.readDir("sub", listed)
	require.NoError(t, err)
	assert.Equal(t, []string{"b.txt"}, names)

	// The directory became a link out of the source.
	require.NoError(t, os.RemoveAll(sub))
	require.NoError(t, os.Symlink(outside, sub))
	_, err = w.readDir("sub", listed)
	require.Error(t, err)
	_, err = root.Lstat("sub/o.txt")
	require.Error(t, err, "nothing below it is reachable")
	err = w.file("sub/o.txt", "o.txt")
	require.Error(t, err)

	// A link to another directory of the source is not the directory that was listed.
	require.NoError(t, os.Remove(sub))
	require.NoError(t, os.Symlink("other", sub))
	_, err = w.readDir("sub", listed)
	assert.ErrorContains(t, err, "changed while copying")

	// A file became a link.
	file := filepath.Join(src, "a.txt")
	require.NoError(t, os.Remove(file))
	require.NoError(t, os.Symlink(filepath.Join(outside, "o.txt"), file))
	err = w.file("a.txt", "a.txt")
	require.Error(t, err)
	assert.Zero(t, w.stats.Files)

	// The source directory itself became a link since the caller resolved it.
	moved := src + "-moved"
	require.NoError(t, os.Rename(src, moved))
	require.NoError(t, os.Symlink(outside, src))
	entries, stats, _ := archive(t, []Source{{Path: src, Name: "src"}}, Options{})
	assert.Equal(t, map[string]entry{"src": {Type: tar.TypeSymlink, Mode: 0o777, Linkname: outside}}, entries)
	assert.Equal(t, Stats{Links: 1}, stats, "a link, never the content behind it")
}
