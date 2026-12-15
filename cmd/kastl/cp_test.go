package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/filecopy"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/state"
)

func TestCopyHeader(t *testing.T) {
	repo := "/home/dev/src/proj"
	tests := []struct {
		name, dest, repo string
		multiple         bool
		want             filecopy.Header
		wantErr          string
	}{
		{name: "relative", dest: "data/in", repo: repo, want: filecopy.Header{Dest: repo + "/data/in", Repo: repo}},
		{name: "dot", dest: ".", repo: repo, want: filecopy.Header{Dest: repo, Repo: repo}},
		{name: "trailing slash", dest: "data/", repo: repo, want: filecopy.Header{Dest: repo + "/data", Repo: repo, DirDest: true}},
		{name: "absolute", dest: "/tmp//x/../y", repo: repo, want: filecopy.Header{Dest: "/tmp/y", Repo: repo}},
		{name: "several sources", dest: "/tmp", multiple: true, want: filecopy.Header{Dest: "/tmp", Multiple: true}},
		{name: "spaces and newline", dest: "a b\nc", repo: repo, want: filecopy.Header{Dest: repo + "/a b\nc", Repo: repo}},
		{name: "relative without repository", dest: "x", wantErr: "give an absolute destination"},
		{name: "empty", dest: "", repo: repo, wantErr: "empty"},
		{name: "NUL", dest: "a\x00b", repo: repo, wantErr: "NUL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := copyHeader(tt.dest, tt.repo, tt.multiple)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCopySources(t *testing.T) {
	dir := t.TempDir()
	kastlDir := filepath.Join(dir, "kastl")
	require.NoError(t, os.MkdirAll(kastlDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f.txt"), nil, 0o644))
	require.NoError(t, os.Symlink("f.txt", filepath.Join(dir, "link")))
	realDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)

	// A way to the sources through a symlinked directory is the user's own: resolved.
	require.NoError(t, os.Symlink(dir, filepath.Join(dir, "way")))
	// A link into kastl's directory, as a VM could leave it in a folder it writes to.
	require.NoError(t, os.Symlink(kastlDir, filepath.Join(dir, "keys")))
	args := []string{filepath.Join(dir, "f.txt"), filepath.Join(dir, "link"), filepath.Join(dir, "way", "link"),
		filepath.Join(dir, "keys")}

	// A symlink on the command line is copied as a link, with a note.
	var notes bytes.Buffer
	sources, err := copySources(args, []string{kastlDir}, false, &notes)
	require.NoError(t, err)
	assert.Equal(t, []filecopy.Source{
		{Path: filepath.Join(realDir, "f.txt"), Name: "f.txt"},
		{Path: filepath.Join(realDir, "link"), Name: "link"},
		{Path: filepath.Join(realDir, "link"), Name: "link"},
		{Path: filepath.Join(realDir, "keys"), Name: "keys"},
	}, sources)
	assert.Equal(t, 3, strings.Count(notes.String(), "is a symlink: copied as a link (-L copies its target)"))

	// With -L its target is copied under the link's name, but never kastl's directories.
	notes.Reset()
	sources, err = copySources(args[:3], []string{kastlDir}, true, &notes)
	require.NoError(t, err)
	assert.Equal(t, []filecopy.Source{
		{Path: filepath.Join(realDir, "f.txt"), Name: "f.txt"},
		{Path: filepath.Join(realDir, "f.txt"), Name: "link"},
		{Path: filepath.Join(realDir, "f.txt"), Name: "link"},
	}, sources)
	assert.Empty(t, notes.String())
	_, err = copySources(args[3:], []string{kastlDir}, true, &notes)
	assert.ErrorContains(t, err, "kastl's own directory")

	for _, follow := range []bool{false, true} {
		_, err = copySources([]string{dir}, []string{kastlDir}, follow, &notes)
		assert.ErrorContains(t, err, "kastl's own directory")
		_, err = copySources([]string{"/"}, nil, follow, &notes)
		assert.ErrorContains(t, err, "has no name")
		_, err = copySources([]string{filepath.Join(dir, "missing")}, nil, follow, &notes)
		assert.ErrorContains(t, err, "no such file")
		_, err = copySources([]string{filepath.Join(dir, "missing", "f.txt")}, nil, follow, &notes)
		assert.ErrorContains(t, err, "no such file")
	}
}

func TestCopySummary(t *testing.T) {
	assert.Equal(t, "1 file (5 B)", copySummary(filecopy.Stats{Files: 1, Bytes: 5}))
	assert.Equal(t, "0 files (0 B), 1 directory", copySummary(filecopy.Stats{Dirs: 1}))
	assert.Equal(t, "2 files (2.0 KiB), 3 directories, 1 symlink, 2 skipped",
		copySummary(filecopy.Stats{Files: 2, Bytes: 2048, Dirs: 3, Links: 1, Skipped: 2}))
}

func TestRequireAgentLevel(t *testing.T) {
	err := requireAgentLevel(state.ImageInfo{AgentLevel: seed.CopyAgentLevel - 1}, seed.CopyAgentLevel, "kastl cp")
	assert.ErrorContains(t, err, "does not support kastl cp: rebuild the image with 'kastl restart --rebuild'")
	assert.NoError(t, requireAgentLevel(state.ImageInfo{AgentLevel: seed.CopyAgentLevel}, seed.CopyAgentLevel, "kastl cp"))
	// Images from before agent levels were recorded have level 0.
	assert.Error(t, requireAgentLevel(state.ImageInfo{}, seed.EgressAgentLevel, egressFeatures))
	assert.LessOrEqual(t, seed.CopyAgentLevel, seed.AgentLevel, "new images must support kastl cp")
}

func TestCappedBuffer(t *testing.T) {
	var b cappedBuffer
	n, err := b.Write(make([]byte, maxCaptured+10))
	require.NoError(t, err)
	assert.Equal(t, maxCaptured+10, n)
	_, err = b.Write([]byte("more"))
	require.NoError(t, err)
	assert.Len(t, b.String(), maxCaptured)
}

// closedPipe is a receiver that ended: every write fails.
type closedPipe struct{}

func (closedPipe) Write([]byte) (int, error) { return 0, os.ErrClosed }
func (closedPipe) Close() error              { return os.ErrClosed }

func TestVMPipeMarksWriteErrors(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.txt")
	require.NoError(t, os.WriteFile(file, bytes.Repeat([]byte("x"), 1<<16), 0o644))
	sources := []filecopy.Source{{Path: file, Name: "a.txt"}}

	// The VM ended: the error is the pipe's, so the receiver's exit status explains it.
	_, err := filecopy.Write(vmPipe{closedPipe{}}, sources, filecopy.Options{})
	require.Error(t, err)
	assert.ErrorIs(t, err, errVMPipe)
	assert.ErrorIs(t, vmPipe{closedPipe{}}.Close(), errVMPipe)

	// A host error is not one.
	_, err = filecopy.Write(vmPipe{nopWriteCloser{}}, []filecopy.Source{{Path: filepath.Join(dir, "gone"), Name: "gone"}}, filecopy.Options{})
	require.Error(t, err)
	assert.NotErrorIs(t, err, errVMPipe)
}

type nopWriteCloser struct{}

func (nopWriteCloser) Write(b []byte) (int, error) { return len(b), nil }
func (nopWriteCloser) Close() error                { return nil }
