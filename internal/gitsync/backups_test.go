package gitsync

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newBackupRepo returns a host repository with three backups:
// 20261201-090000/main (two commits on no branch), 20261202-100000/feature/x (merged into
// main, redundant) and 20261203-110000/main (one commit, on no branch).
func newBackupRepo(t *testing.T) Repo {
	t.Helper()
	dir := newHostRepo(t)

	// Two VM-only commits on a side line, saved and then dropped.
	gitIn(t, dir, "switch", "-q", "-c", "lost")
	commitFile(t, dir, "a.txt", "lost one")
	commitFile(t, dir, "b.txt", "lost two")
	gitIn(t, dir, "update-ref", BackupPrefix+"20261201-090000/main", "HEAD")

	// A commit that was merged into main later: its backup is redundant.
	gitIn(t, dir, "switch", "-q", "main")
	gitIn(t, dir, "switch", "-q", "-c", "merged")
	commitFile(t, dir, "c.txt", "merged later")
	gitIn(t, dir, "update-ref", BackupPrefix+"20261202-100000/feature/x", "HEAD")
	gitIn(t, dir, "switch", "-q", "main")
	gitIn(t, dir, "merge", "-q", "--ff-only", "merged")

	gitIn(t, dir, "switch", "-q", "-c", "lost2")
	commitFile(t, dir, "d.txt", "lost three \x1b[2J")
	gitIn(t, dir, "update-ref", BackupPrefix+"20261203-110000/main", "HEAD")

	gitIn(t, dir, "switch", "-q", "main")
	gitIn(t, dir, "branch", "-q", "-D", "lost", "lost2", "merged")
	// Not made by kastl: ignored.
	gitIn(t, dir, "update-ref", BackupPrefix+"handmade", "HEAD")
	return Repo{Dir: dir}
}

func TestBackups(t *testing.T) {
	ctx := context.Background()
	repo := newBackupRepo(t)

	backups, err := repo.Backups(ctx)
	require.NoError(t, err)
	require.Len(t, backups, 3)

	newest := backups[0]
	assert.Equal(t, "20261203-110000/main", newest.ID)
	assert.Equal(t, BackupPrefix+"20261203-110000/main", newest.Ref)
	assert.Equal(t, "main", newest.Branch)
	assert.Equal(t, time.Date(2026, 12, 3, 11, 0, 0, 0, time.Local), newest.Time)
	assert.Equal(t, "lost three \x1b[2J", newest.Subject, "raw; the caller sanitizes")
	assert.Equal(t, 1, newest.Unique)
	assert.False(t, newest.Redundant())
	assert.Equal(t, "main-20261203-110000", newest.RestoreBranchName())

	merged := backups[1]
	assert.Equal(t, "feature/x", merged.Branch, "branch names may contain slashes")
	assert.Equal(t, 0, merged.Unique)
	assert.True(t, merged.Redundant())

	assert.Equal(t, "20261201-090000/main", backups[2].ID)
	assert.Equal(t, 2, backups[2].Unique)
}

func TestBackupsEmpty(t *testing.T) {
	backups, err := Repo{Dir: newHostRepo(t)}.Backups(context.Background())
	require.NoError(t, err)
	assert.Empty(t, backups)
}

func TestFindBackup(t *testing.T) {
	ctx := context.Background()
	repo := newBackupRepo(t)

	b, err := repo.FindBackup(ctx, "20261202-100000/feature/x")
	require.NoError(t, err)
	assert.Equal(t, "feature/x", b.Branch)

	b, err = repo.FindBackup(ctx, BackupPrefix+"20261201-090000/main")
	require.NoError(t, err, "the full ref works as well")
	assert.Equal(t, 2, b.Unique)

	_, err = repo.FindBackup(ctx, "20991231-000000/main")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kastl backups")
}

func TestRestoreBackup(t *testing.T) {
	ctx := context.Background()
	repo := newBackupRepo(t)
	b, err := repo.FindBackup(ctx, "20261201-090000/main")
	require.NoError(t, err)

	require.NoError(t, repo.RestoreBackup(ctx, b, b.RestoreBranchName()))
	assert.Equal(t, b.Head, gitIn(t, repo.Dir, "rev-parse", "refs/heads/main-20261201-090000"))

	// Now on a branch: the backup is redundant.
	b, err = repo.FindBackup(ctx, b.ID)
	require.NoError(t, err)
	assert.True(t, b.Redundant())

	tests := []struct {
		name    string
		branch  string
		wantErr string
	}{
		{name: "existing branch", branch: "main", wantErr: "exists already"},
		{name: "option-like name", branch: "-f", wantErr: "invalid branch name"},
		{name: "invalid ref name", branch: "a..b", wantErr: "invalid branch name"},
		{name: "empty", branch: "", wantErr: "invalid branch name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := repo.RestoreBackup(ctx, b, tt.branch)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestDeleteBackup(t *testing.T) {
	ctx := context.Background()
	repo := newBackupRepo(t)
	b, err := repo.FindBackup(ctx, "20261202-100000/feature/x")
	require.NoError(t, err)

	require.NoError(t, repo.DeleteBackup(ctx, b))
	backups, err := repo.Backups(ctx)
	require.NoError(t, err)
	assert.Len(t, backups, 2)

	// A backup that changed since it was listed is not deleted.
	stale, err := repo.FindBackup(ctx, "20261203-110000/main")
	require.NoError(t, err)
	gitIn(t, repo.Dir, "update-ref", stale.Ref, "HEAD")
	assert.Error(t, repo.DeleteBackup(ctx, stale))

	assert.Error(t, repo.DeleteBackup(ctx, Backup{Ref: "refs/heads/main", Head: stale.Head}), "only backup refs")
}

func TestParseBackupRef(t *testing.T) {
	tests := []struct {
		ref    string
		ok     bool
		branch string
		zero   bool
	}{
		{ref: BackupPrefix + "20261203-143012/main", ok: true, branch: "main"},
		{ref: BackupPrefix + "20261203-143012/a/b", ok: true, branch: "a/b"},
		{ref: BackupPrefix + "notatime/main", ok: true, branch: "main", zero: true},
		{ref: BackupPrefix + "20261203-143012", ok: false},
		{ref: BackupPrefix + "/main", ok: false},
		{ref: "refs/heads/main", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			b, ok := parseBackupRef(tt.ref)
			assert.Equal(t, tt.ok, ok)
			if !ok {
				return
			}
			assert.Equal(t, tt.branch, b.Branch)
			assert.Equal(t, tt.zero, b.Time.IsZero())
		})
	}
}
