package logcap

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testLimit = 4 << 10

func readLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func TestWriterBelowLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	require.NoError(t, os.WriteFile(path, []byte("early\n"), 0o600))

	w, err := Open(path, testLimit)
	require.NoError(t, err)
	n, err := w.Write([]byte("line\n"))
	require.NoError(t, err)
	assert.Equal(t, 5, n)
	require.NoError(t, w.Close())

	assert.Equal(t, "early\nline\n", readLog(t, path), "appends to existing content")
	assert.Zero(t, w.Dropped())
}

func TestWriterKeepsHeadAndTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	w, err := Open(path, testLimit)
	require.NoError(t, err)

	var written int
	for i := range 2000 {
		line := fmt.Sprintf("line %04d\n", i)
		_, err = w.Write([]byte(line))
		require.NoError(t, err)
		written += len(line)

		info, err := os.Stat(path)
		require.NoError(t, err)
		require.LessOrEqual(t, info.Size(), int64(testLimit), "never above the limit")
	}
	require.NoError(t, w.Close())

	content := readLog(t, path)
	assert.True(t, strings.HasPrefix(content, "line 0000\nline 0001\n"), "the head stays")
	assert.True(t, strings.HasSuffix(content, "line 1998\nline 1999\n"), "the newest lines stay")
	assert.Equal(t, 1, strings.Count(content, "bytes dropped"), "one marker, updated in place")

	// Whole lines only, and every byte is either kept or counted.
	head, tail, found := strings.Cut(content, "… ")
	require.True(t, found)
	_, tail, found = strings.Cut(tail, " …\n")
	require.True(t, found)
	for _, line := range strings.Split(strings.TrimSuffix(head+tail, "\n"), "\n") {
		assert.Regexp(t, `^line \d{4}$`, line)
	}
	kept := int64(len(head) + len(tail))
	assert.Equal(t, int64(written), kept+w.Dropped())
	assert.Contains(t, content, fmt.Sprintf("… %d bytes dropped (log limited to 4096 bytes) …", w.Dropped()))
}

func TestWriterHugeWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	w, err := Open(path, testLimit)
	require.NoError(t, err)
	_, err = w.Write([]byte("start\n"))
	require.NoError(t, err)

	// One write larger than the limit, without line breaks.
	n, err := w.Write([]byte(strings.Repeat("x", 3*testLimit)))
	require.NoError(t, err)
	assert.Equal(t, 3*testLimit, n)
	require.NoError(t, w.Close())

	content := readLog(t, path)
	assert.LessOrEqual(t, len(content), testLimit)
	assert.True(t, strings.HasPrefix(content, "start\n… "))
	assert.True(t, strings.HasSuffix(content, strings.Repeat("x", testLimit/2)))
}

func TestWriterReopenAndReaders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	w, err := Open(path, testLimit)
	require.NoError(t, err)

	var files []*os.File
	w.OnReopen(func(f *os.File) { files = append(files, f) })
	require.Len(t, files, 1, "called with the current file")

	// A reader that opened the log before a trim keeps a complete old file.
	_, err = w.Write([]byte(strings.Repeat("a\n", testLimit/2)))
	require.NoError(t, err)
	before, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = before.Close() }()

	_, err = w.Write([]byte("b\n"))
	require.NoError(t, err)
	require.Len(t, files, 2, "called after the trim")
	info, err := before.Stat()
	require.NoError(t, err)
	assert.Equal(t, int64(testLimit), info.Size())

	_, err = os.Stat(path + ".tmp")
	assert.ErrorIs(t, err, os.ErrNotExist, "no temporary file left")
	require.NoError(t, w.Close())
	require.NoError(t, w.Close(), "closing twice is fine")
	_, err = w.Write([]byte("late"))
	assert.ErrorIs(t, err, os.ErrClosed)
}

func TestWriterConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	w, err := Open(path, testLimit)
	require.NoError(t, err)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 200 {
				_, _ = fmt.Fprintf(w, "writer %d line %d\n", i, j)
			}
		})
	}
	wg.Wait()
	require.NoError(t, w.Close())

	content := readLog(t, path)
	assert.LessOrEqual(t, len(content), testLimit)
	for line := range strings.Lines(content) {
		assert.Regexp(t, `^(writer \d line \d+|… \d+ bytes dropped .* …)\n$`, line)
	}
}

func TestOpenErrors(t *testing.T) {
	dir := t.TempDir()
	_, err := Open(filepath.Join(dir, "log"), 100)
	assert.ErrorContains(t, err, "below")

	_, err = Open(filepath.Join(dir, "missing", "log"), testLimit)
	assert.ErrorContains(t, err, "open log")

	target := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(target, nil, 0o600))
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(target, link))
	_, err = Open(link, testLimit)
	assert.Error(t, err, "does not follow a symlink")
}

func TestWriterHeadWithoutLineBreak(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	w, err := Open(path, testLimit)
	require.NoError(t, err)
	_, err = w.Write([]byte(strings.Repeat("h", testLimit)))
	require.NoError(t, err)
	_, err = w.Write([]byte("next\n"))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	content := readLog(t, path)
	assert.True(t, strings.HasPrefix(content, strings.Repeat("h", testLimit/4)+"\n… "), "the marker starts a line")
	assert.True(t, strings.HasSuffix(content, "next\n"))
}

// blockTemporaryFile puts a non-empty directory where trim writes its temporary file.
func blockTemporaryFile(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.Mkdir(path+".tmp", 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(path+".tmp", "x"), nil, 0o600))
}

func TestWriterTrimInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	w, err := Open(path, testLimit)
	require.NoError(t, err)
	var reopened int
	w.OnReopen(func(*os.File) { reopened++ })
	_, err = w.Write([]byte(strings.Repeat("a\n", testLimit/2)))
	require.NoError(t, err)

	// No second copy possible (like a full tmpfs): the file is trimmed in place.
	blockTemporaryFile(t, path)
	for range 3 {
		_, err = w.Write([]byte(strings.Repeat("b\n", testLimit/8)))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())

	content := readLog(t, path)
	assert.LessOrEqual(t, len(content), testLimit)
	assert.True(t, strings.HasPrefix(content, "a\na\n"))
	assert.True(t, strings.HasSuffix(content, "b\nb\n"))
	assert.Equal(t, 1, strings.Count(content, "bytes dropped"))
	assert.Equal(t, 1, reopened, "same file: only the first call")
}

func TestWriterTrimFailureDrops(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	w, err := Open(path, testLimit)
	require.NoError(t, err)
	_, err = w.Write([]byte(strings.Repeat("a\n", testLimit/2)))
	require.NoError(t, err)

	// Neither a temporary file nor writing the log itself (read-only) works.
	blockTemporaryFile(t, path)
	require.NoError(t, os.Chmod(path, 0o400))
	n, err := w.Write([]byte("b\n"))
	require.NoError(t, err, "a log never fails its source")
	assert.Equal(t, 2, n)
	assert.Equal(t, int64(2), w.Dropped())
	assert.Len(t, readLog(t, path), testLimit, "unchanged")
	require.NoError(t, w.Close())
}

func TestWriterLogChangedOutside(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	w, err := Open(path, testLimit)
	require.NoError(t, err)
	_, err = w.Write([]byte(strings.Repeat("a\n", testLimit))) // Trimmed once.
	require.NoError(t, err)

	// The user empties the log while it is written.
	require.NoError(t, os.Truncate(path, 0))
	_, err = w.Write([]byte(strings.Repeat("b\n", testLimit/4)))
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat("b\n", testLimit/4), readLog(t, path), "appended to what is there")

	// And it fills up again: trimmed with a head of its new content.
	for range 4 {
		_, err = w.Write([]byte(strings.Repeat("c\n", testLimit/4)))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	content := readLog(t, path)
	assert.LessOrEqual(t, len(content), testLimit)
	assert.True(t, strings.HasPrefix(content, "b\nb\n"))
	assert.True(t, strings.HasSuffix(content, "c\nc\n"))
	assert.NotContains(t, content, "a\n")
}
