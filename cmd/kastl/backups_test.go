package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/gitsync"
)

func TestParseAge(t *testing.T) {
	tests := []struct {
		input   string
		want    time.Duration
		wantErr bool
	}{
		{input: "", want: 0},
		{input: "30d", want: 30 * 24 * time.Hour},
		{input: "1d12h", want: 36 * time.Hour},
		{input: "12h", want: 12 * time.Hour},
		{input: "90m", want: 90 * time.Minute},
		{input: "d", wantErr: true},
		{input: "-1d", wantErr: true},
		{input: "-5h", wantErr: true},
		{input: "soon", wantErr: true},
		{input: "3dx", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := parseAge(tt.input)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSelectPrune(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.Local)
	backups := []gitsync.Backup{
		{ID: "redundant", Time: now.Add(-time.Hour), Unique: 0},
		{ID: "recent", Time: now.Add(-2 * 24 * time.Hour), Unique: 3},
		{ID: "old", Time: now.Add(-40 * 24 * time.Hour), Unique: 1},
		{ID: "no-time", Unique: 2},
	}
	ids := func(selected []gitsync.Backup) []string {
		var out []string
		for _, b := range selected {
			out = append(out, b.ID)
		}
		return out
	}

	assert.Equal(t, []string{"redundant"}, ids(selectPrune(backups, pruneOptions{}, now)), "default: only redundant ones")
	assert.Equal(t, []string{"redundant", "old"},
		ids(selectPrune(backups, pruneOptions{olderThan: 30 * 24 * time.Hour}, now)), "unknown time is never old")
	assert.Equal(t, []string{"redundant", "recent", "old", "no-time"}, ids(selectPrune(backups, pruneOptions{all: true}, now)))
	assert.Empty(t, selectPrune(nil, pruneOptions{all: true}, now))
}

func TestTruncate(t *testing.T) {
	assert.Equal(t, "short", truncate("short", 10))
	assert.Equal(t, "äöüß…", truncate("äöüßxyz", 5), "counts runes, not bytes")
}

// newBackupProject creates a project with a kastl config and two backups in the current
// directory: 20261201-090000/main with one commit on no branch, and the redundant
// 20261202-100000/main pointing at HEAD.
func newBackupProject(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.File), []byte("name: backups\n"), 0o644))
	gitTest(t, dir, "init", "-q", "-b", "main")
	gitTest(t, dir, "add", "-A")
	gitTest(t, dir, "commit", "-q", "-m", "initial")
	gitTest(t, dir, "update-ref", gitsync.BackupPrefix+"20261202-100000/main", "HEAD")
	gitTest(t, dir, "switch", "-q", "-c", "lost")
	gitTest(t, dir, "commit", "-q", "--allow-empty", "-m", "only in the VM")
	gitTest(t, dir, "update-ref", gitsync.BackupPrefix+"20261201-090000/main", "HEAD")
	gitTest(t, dir, "switch", "-q", "main")
	gitTest(t, dir, "branch", "-q", "-D", "lost")
	t.Chdir(dir)
	return dir
}

func TestRestoreAndPruneBackups(t *testing.T) {
	dir := newBackupProject(t)
	require.NoError(t, listBackups(""))

	err := restoreBackup("", "20261201-090000/main", "")
	require.NoError(t, err)
	assert.Equal(t, "only in the VM", gitTest(t, dir, "log", "-1", "--format=%s", "main-20261201-090000"))
	assert.Error(t, restoreBackup("", "20261201-090000/main", ""), "the branch exists now")
	assert.Error(t, restoreBackup("", "missing", ""))

	// Both backups are redundant now; prune deletes them without asking.
	require.NoError(t, pruneBackups("", pruneOptions{dryRun: true}))
	assert.Len(t, refs(t, dir), 2, "dry run deletes nothing")
	require.NoError(t, pruneBackups("", pruneOptions{force: true}))
	assert.Empty(t, refs(t, dir))
	require.NoError(t, pruneBackups("", pruneOptions{force: true}), "nothing left to prune")
}

func TestPruneKeepsUniqueCommits(t *testing.T) {
	dir := newBackupProject(t)

	require.NoError(t, pruneBackups("", pruneOptions{force: true}))
	assert.Equal(t, []string{gitsync.BackupPrefix + "20261201-090000/main"}, refs(t, dir),
		"only the redundant backup is deleted")

	require.NoError(t, pruneBackups("", pruneOptions{all: true, force: true}))
	assert.Empty(t, refs(t, dir))
}

func TestShowRedundantBackup(t *testing.T) {
	newBackupProject(t)
	require.NoError(t, showBackup("", "20261202-100000/main"), "nothing to review, no TUI")
	assert.Error(t, showBackup("", "missing"))
}

// refs returns the backup refs of the repository in dir.
func refs(t *testing.T, dir string) []string {
	t.Helper()
	out := gitTest(t, dir, "for-each-ref", "--format=%(refname)", gitsync.BackupPrefix)
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}
