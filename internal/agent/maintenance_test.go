package agent

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCleanOldEntries(t *testing.T) {
	// The status change time cannot be set into the past, so entries are made "old" by a
	// cutoff in the future and kept "new" by a modification time beyond it.
	var (
		now    = time.Now()
		cutoff = now.Add(time.Hour)
		future = now.Add(2 * time.Hour)
	)

	tests := []struct {
		name        string
		cutoff      time.Time
		wantRemoved int
		wantKept    []string
		wantGone    []string
	}{
		{
			name:        "old entries are removed",
			cutoff:      cutoff,
			wantRemoved: 5, // old.txt, link, nested/deep.txt, nested, keepdir/old.txt
			wantKept:    []string{"keepdir", "fresh.txt"},
			wantGone:    []string{"old.txt", "link", "nested", "keepdir/old.txt"},
		},
		{
			name:     "recent entries are kept",
			cutoff:   now.Add(-time.Hour),
			wantKept: []string{"old.txt", "link", "nested/deep.txt", "keepdir/old.txt", "fresh.txt"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "tmp")
			outside := filepath.Join(base, "outside")
			writeTestFile(t, filepath.Join(outside, "target.txt"), "x")
			writeTestFile(t, filepath.Join(dir, "old.txt"), "x")
			writeTestFile(t, filepath.Join(dir, "nested", "deep.txt"), "x")
			writeTestFile(t, filepath.Join(dir, "keepdir", "old.txt"), "x")
			writeTestFile(t, filepath.Join(dir, "fresh.txt"), "x")
			require.NoError(t, os.Symlink(outside, filepath.Join(dir, "link")))
			require.NoError(t, os.Chtimes(filepath.Join(dir, "fresh.txt"), future, future))
			// keepdir is recently modified: emptied, but kept.
			require.NoError(t, os.Chtimes(filepath.Join(dir, "keepdir"), future, future))

			removed, errs := cleanOldEntries(dir, tt.cutoff)
			assert.Empty(t, errs)
			assert.Equal(t, tt.wantRemoved, removed)
			assert.DirExists(t, dir, "the cleaned directory itself must be kept")
			assert.FileExists(t, filepath.Join(outside, "target.txt"), "symlinks must not be followed")
			for _, p := range tt.wantKept {
				_, err := os.Lstat(filepath.Join(dir, p))
				assert.NoError(t, err, "%s must be kept", p)
			}
			for _, p := range tt.wantGone {
				_, err := os.Lstat(filepath.Join(dir, p))
				assert.ErrorIs(t, err, os.ErrNotExist, "%s must be removed", p)
			}
		})
	}
}

func TestCleanOldEntriesMissingDir(t *testing.T) {
	removed, errs := cleanOldEntries(filepath.Join(t.TempDir(), "missing"), time.Now())
	assert.Zero(t, removed)
	assert.Empty(t, errs)
}

func TestCleanOldEntriesRejectsSymlinkRoot(t *testing.T) {
	base := t.TempDir()
	writeTestFile(t, filepath.Join(base, "real", "file.txt"), "x")
	require.NoError(t, os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link")))

	_, errs := cleanOldEntries(filepath.Join(base, "link"), time.Now().Add(time.Hour))
	assert.NotEmpty(t, errs)
	assert.FileExists(t, filepath.Join(base, "real", "file.txt"))
}

func TestFstrimMissingPath(t *testing.T) {
	_, err := fstrim(filepath.Join(t.TempDir(), "missing"))
	assert.Error(t, err)
}

func TestCleanOldEntriesDepthLimit(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "a", "b", "file.txt"), "x")
	writeTestFile(t, filepath.Join(dir, "a", "b", "c", "deep.txt"), "x")
	writeTestFile(t, filepath.Join(dir, "x", "y", "z", "deep.txt"), "x")

	removed, errs := cleanOldEntriesDepth(dir, time.Now().Add(time.Hour), 2)
	require.Len(t, errs, 1, "skipped subtrees are reported once")
	assert.Contains(t, errs[0].Error(), "deeper than 2 levels")
	assert.Equal(t, 1, removed, "only a/b/file.txt is within the limit")
	assert.NoFileExists(t, filepath.Join(dir, "a", "b", "file.txt"))
	assert.FileExists(t, filepath.Join(dir, "a", "b", "c", "deep.txt"))
	assert.FileExists(t, filepath.Join(dir, "x", "y", "z", "deep.txt"))
}

func TestCleanOldEntriesLargeDirectory(t *testing.T) {
	dir := t.TempDir()
	count := 3*cleanReadChunk + 7
	for i := range count {
		writeTestFile(t, filepath.Join(dir, "big", strconv.Itoa(i)), "x")
	}

	removed, errs := cleanOldEntries(dir, time.Now().Add(time.Hour))
	assert.Empty(t, errs)
	assert.Equal(t, count+1, removed, "all files and the emptied directory")
	assert.NoDirExists(t, filepath.Join(dir, "big"))
}
