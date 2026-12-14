package gitsync

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// backupStampLayout is the time format of the stamp in backup refs (local time).
const backupStampLayout = "20060102-150405"

// Backup is a saved VM branch under BackupPrefix: refs/kastl-backup/<stamp>/<branch>.
// 'kastl push --force' and 'kastl destroy' create them before VM-only commits would be lost.
type Backup struct {
	// Ref is the full ref, e.g. refs/kastl-backup/20261203-143012/main.
	Ref string
	// ID is the ref without BackupPrefix, e.g. 20261203-143012/main; it names the backup
	// in the CLI.
	ID string
	// Time is when the backup was made, zero if the stamp is malformed.
	Time time.Time
	// Branch is the VM branch that was saved (from the VM, untrusted).
	Branch string
	// Head is the saved commit.
	Head string
	// Subject is the subject of the saved commit (from the VM, untrusted).
	Subject string
	// Unique counts the saved commits that are on no local branch. 0 means everything is
	// in a branch already and the backup is redundant.
	Unique int
}

// Redundant reports whether all commits of the backup are on a local branch already.
func (b Backup) Redundant() bool {
	return b.Unique == 0
}

// Backups returns the backups of the repository, newest first.
func (r Repo) Backups(ctx context.Context) ([]Backup, error) {
	q := r.quiet()
	out, err := q.git(ctx, "for-each-ref", "--format=%(refname)%00%(objectname)%00%(contents:subject)", BackupPrefix)
	if err != nil {
		return nil, fmt.Errorf("list backups: %w", err)
	}

	var backups []Backup
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, "\x00", 3)
		if len(fields) != 3 {
			return nil, fmt.Errorf("parse backup line %q", line)
		}
		backup, ok := parseBackupRef(fields[0])
		if !ok {
			continue // Not created by kastl (e.g. made by hand); left alone.
		}
		backup.Head, backup.Subject = fields[1], fields[2]

		count, err := q.git(ctx, "rev-list", "--count", backup.Head, "--not", "--branches", "--")
		if err != nil {
			return nil, fmt.Errorf("count commits of backup %s: %w", backup.ID, err)
		}
		backup.Unique, err = strconv.Atoi(strings.TrimSpace(count))
		if err != nil {
			return nil, fmt.Errorf("parse commit count %q: %w", count, err)
		}
		backups = append(backups, backup)
	}

	sort.SliceStable(backups, func(i, j int) bool { return backups[i].ID > backups[j].ID })
	return backups, nil
}

// parseBackupRef splits refs/kastl-backup/<stamp>/<branch> into a Backup without commit data.
func parseBackupRef(ref string) (Backup, bool) {
	id, ok := strings.CutPrefix(ref, BackupPrefix)
	if !ok {
		return Backup{}, false
	}
	stamp, branch, ok := strings.Cut(id, "/")
	if !ok || stamp == "" || branch == "" {
		return Backup{}, false
	}
	b := Backup{Ref: ref, ID: id, Branch: branch}
	t, err := time.ParseInLocation(backupStampLayout, stamp, time.Local)
	if err == nil {
		b.Time = t
	}
	return b, true
}

// FindBackup returns the backup with the given ID (or full ref).
func (r Repo) FindBackup(ctx context.Context, id string) (Backup, error) {
	backups, err := r.Backups(ctx)
	if err != nil {
		return Backup{}, err
	}
	id = strings.TrimPrefix(id, BackupPrefix)
	for _, b := range backups {
		if b.ID == id {
			return b, nil
		}
	}
	return Backup{}, fmt.Errorf("no backup %q (see 'kastl backups')", id)
}

// DeleteBackup removes the backup ref, but only if it still points to the listed commit.
func (r Repo) DeleteBackup(ctx context.Context, b Backup) error {
	if !strings.HasPrefix(b.Ref, BackupPrefix) {
		return fmt.Errorf("not a backup ref: %s", b.Ref)
	}
	_, err := r.quiet().git(ctx, "update-ref", "-d", b.Ref, b.Head)
	if err != nil {
		return fmt.Errorf("delete backup %s: %w", b.ID, err)
	}
	return nil
}

// RestoreBackup creates the local branch name at the backup's commit. It fails if the
// branch exists.
func (r Repo) RestoreBackup(ctx context.Context, b Backup, name string) error {
	if name == "" || strings.HasPrefix(name, "-") {
		return fmt.Errorf("invalid branch name %q", name)
	}
	_, err := r.quiet().git(ctx, "check-ref-format", "--branch", name)
	if err != nil {
		return fmt.Errorf("invalid branch name %q", name)
	}
	_, err = r.ResolveCommit(ctx, "refs/heads/"+name)
	if err == nil {
		return fmt.Errorf("branch %s exists already, choose another name", name)
	}
	_, err = r.quiet().git(ctx, "branch", "--no-track", name, b.Head)
	if err != nil {
		return fmt.Errorf("create branch %s: %w", name, err)
	}
	return nil
}

// RestoreBranchName returns the default branch name for restoring a backup, e.g.
// main-20261203-143012.
func (b Backup) RestoreBranchName() string {
	stamp, _, _ := strings.Cut(b.ID, "/")
	return b.Branch + "-" + stamp
}
