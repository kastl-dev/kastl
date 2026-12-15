package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/gitsync"
	"github.com/kastl-dev/kastl/internal/review"
	"github.com/kastl-dev/kastl/internal/termsafe"
	"github.com/kastl-dev/kastl/internal/tui"
)

const (
	flagAll       = "all"
	flagOlderThan = "older-than"

	// backupTimeLayout formats the backup time in the list.
	backupTimeLayout = "2006-01-02 15:04"
	// backupsTimeout bounds the git commands of the backups subcommands.
	backupsTimeout = time.Minute
)

// registerBackups adds the backups command with its subcommands.
func registerBackups(app *grumble.App) {
	backups := &grumble.Command{
		Name:      "backups",
		Help:      "list, restore, review and clean up the saved VM commits (refs/kastl-backup/)",
		HelpGroup: groupRepository,
		Run: func(c *grumble.Context) error {
			return listBackups(vmFlag(c))
		},
	}
	backups.AddCommand(&grumble.Command{
		Name: "show",
		Help: "review a backup in the review UI like 'kastl merge' and fast-forward the current branch to it",
		Args: func(a *grumble.Args) {
			a.String("id", "backup ID (see 'kastl backups')")
		},
		Run: func(c *grumble.Context) error {
			return showBackup(vmFlag(c), c.Args.String("id"))
		},
	})
	backups.AddCommand(&grumble.Command{
		Name: "restore",
		Help: "create a branch from a backup (default name: <branch>-<time>)",
		Args: func(a *grumble.Args) {
			a.String("id", "backup ID (see 'kastl backups')")
			a.String("branch", "name of the new branch", grumble.Default(""))
		},
		Run: func(c *grumble.Context) error {
			return restoreBackup(vmFlag(c), c.Args.String("id"), c.Args.String("branch"))
		},
	})
	backups.AddCommand(&grumble.Command{
		Name: "prune",
		Help: "delete redundant backups (all commits on a branch), optionally also old or all ones",
		Flags: func(f *grumble.Flags) {
			f.String("o", flagOlderThan, "", "also delete backups older than this, e.g. 30d or 12h (their commits are lost)")
			f.Bool("a", flagAll, false, "delete all backups (their commits are lost)")
			f.Bool("n", flagDryRun, false, "only show what would be deleted")
			f.Bool("f", flagForce, false, "do not ask for confirmation")
		},
		Run: func(c *grumble.Context) error {
			olderThan, err := parseAge(c.Flags.String(flagOlderThan))
			if err != nil {
				return fmt.Errorf("--%s: %w", flagOlderThan, err)
			}
			return pruneBackups(vmFlag(c), pruneOptions{
				all:       c.Flags.Bool(flagAll),
				olderThan: olderThan,
				dryRun:    c.Flags.Bool(flagDryRun),
				force:     c.Flags.Bool(flagForce),
			})
		},
	})
	app.AddCommand(backups)
}

// backupsRepo loads the workspace and returns its host repository.
func backupsRepo(vmID string) (gitsync.Repo, error) {
	ws, err := loadWorkspace(vmID)
	if err != nil {
		return gitsync.Repo{}, err
	}
	return gitsync.Repo{Dir: ws.Dir, Output: os.Stderr}, nil
}

// listBackups prints the backups of the project.
func listBackups(vmID string) error {
	repo, err := backupsRepo(vmID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), backupsTimeout)
	defer cancel()

	backups, err := repo.Backups(ctx)
	if err != nil {
		return err
	}
	if len(backups) == 0 {
		fmt.Println("No backups. 'kastl push --force' and 'kastl destroy' save VM-only commits here.")
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tTIME\tBRANCH\tCOMMITS\tLAST COMMIT")
	for _, b := range backups {
		// ID, branch and subject come from the VM.
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", termsafe.Line(b.ID), backupTime(b), termsafe.Line(b.Branch),
			backupCommits(b), termsafe.Line(truncate(b.Subject, 60)))
	}
	_ = w.Flush() // Writing to stdout.

	fmt.Println()
	fmt.Println("Review and merge:  kastl backups show <id>")
	fmt.Println("Restore a branch:  kastl backups restore <id> [branch]")
	fmt.Println("Clean up:          kastl backups prune   (redundant ones; --older-than 30d, --all)")
	return nil
}

// backupTime formats the time of a backup, "-" if unknown.
func backupTime(b gitsync.Backup) string {
	if b.Time.IsZero() {
		return "-"
	}
	return b.Time.Format(backupTimeLayout)
}

// backupCommits describes the commits only the backup has.
func backupCommits(b gitsync.Backup) string {
	if b.Redundant() {
		return "in a branch"
	}
	return fmt.Sprintf("%d only here", b.Unique)
}

// truncate shortens s to max runes.
func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max-1]) + "…"
}

// showBackup opens the review of a backup's commits and fast-forwards the current branch
// to it if confirmed, like the review UI of 'kastl merge'.
func showBackup(vmID, id string) error {
	repo, err := backupsRepo(vmID)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()

	b, err := repo.FindBackup(ctx, id)
	if err != nil {
		return err
	}
	if b.Redundant() {
		fmt.Printf("All commits of %s are on a branch already, nothing to review.\n", termsafe.Line(b.ID))
		return nil
	}
	current, err := repo.CurrentBranch(ctx)
	if err != nil {
		return err
	}
	// Pin the reviewed range: the merge must not pick up a moved HEAD.
	base, err := repo.ResolveCommit(ctx, "HEAD")
	if err != nil {
		return err
	}

	model, err := tui.NewMergeReview(review.Source{Dir: repo.Dir, Base: base, Head: b.Head, SensitivePaths: projectSensitivePaths(repo.Dir)},
		fmt.Sprintf("kastl backups · %s ← %s (%s)", current, termsafe.Line(b.ID), shortHash(b.Head)))
	if err != nil {
		return err
	}
	merge, err := tui.Run(model)
	if err != nil {
		return err
	}
	if !merge {
		fmt.Println("Not merged.")
		return nil
	}

	err = repo.MergeFastForward(ctx, current, base, b.Head)
	if err != nil {
		return fmt.Errorf("%w (if %s diverged, restore the backup as a branch: kastl backups restore %s)",
			err, current, termsafe.Line(b.ID))
	}
	fmt.Printf("Merged %s into %s. The backup is redundant now ('kastl backups prune').\n", termsafe.Line(b.ID), current)
	return nil
}

// restoreBackup creates a branch from a backup.
func restoreBackup(vmID, id, name string) error {
	repo, err := backupsRepo(vmID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), backupsTimeout)
	defer cancel()

	b, err := repo.FindBackup(ctx, id)
	if err != nil {
		return err
	}
	if name == "" {
		name = b.RestoreBranchName()
	}
	err = repo.RestoreBackup(ctx, b, name)
	if err != nil {
		return err
	}
	fmt.Printf("Created branch %s at %s (%s).\n", termsafe.Line(name), shortHash(b.Head), termsafe.Line(b.Subject))
	fmt.Println("The backup is redundant now ('kastl backups prune').")
	return nil
}

// pruneOptions selects the backups prune deletes.
type pruneOptions struct {
	// all deletes every backup.
	all bool
	// olderThan also deletes backups older than this; 0 disables it.
	olderThan time.Duration
	dryRun    bool
	force     bool
}

// selectPrune returns the backups prune deletes: the redundant ones, plus all with
// opts.all, plus those older than opts.olderThan.
func selectPrune(backups []gitsync.Backup, opts pruneOptions, now time.Time) []gitsync.Backup {
	var selected []gitsync.Backup
	for _, b := range backups {
		old := opts.olderThan > 0 && !b.Time.IsZero() && now.Sub(b.Time) > opts.olderThan
		if opts.all || b.Redundant() || old {
			selected = append(selected, b)
		}
	}
	return selected
}

// pruneBackups deletes the selected backups after a preview and confirmation.
func pruneBackups(vmID string, opts pruneOptions) error {
	repo, err := backupsRepo(vmID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), backupsTimeout)
	defer cancel()

	backups, err := repo.Backups(ctx)
	if err != nil {
		return err
	}
	selected := selectPrune(backups, opts, time.Now())
	kept := len(backups) - len(selected)
	if len(selected) == 0 {
		fmt.Println("Nothing to prune.")
		printKept(kept)
		return nil
	}

	lost := 0
	fmt.Println("Backups to delete:")
	for _, b := range selected {
		note := "redundant, all commits on a branch"
		if !b.Redundant() {
			note = fmt.Sprintf("⚠ %d commit(s) only here are lost", b.Unique)
			lost += b.Unique
		}
		fmt.Printf("  %s  %s  (%s)\n", termsafe.Line(b.ID), termsafe.Line(truncate(b.Subject, 50)), note)
	}
	printKept(kept)
	if opts.dryRun {
		return nil
	}
	if !opts.force {
		prompt := "Delete them?"
		if lost > 0 {
			prompt = fmt.Sprintf("Delete them, losing %d commit(s)?", lost)
		}
		err = confirm(prompt)
		if err != nil {
			return err
		}
	}

	var errs []error
	for _, b := range selected {
		err := repo.DeleteBackup(ctx, b)
		if err != nil {
			errs = append(errs, err)
		}
	}
	err = errors.Join(errs...)
	if err != nil {
		return err
	}
	fmt.Printf("Deleted %d backup(s).\n", len(selected))
	return nil
}

// printKept explains why prune leaves backups alone: they hold commits that are on no
// branch, so deleting them would lose work.
func printKept(kept int) {
	if kept == 0 {
		return
	}
	fmt.Printf("Kept %d backup(s) with commits on no branch (see 'kastl backups'):\n", kept)
	fmt.Println("  keep the commits:  kastl backups show <id>  or  kastl backups restore <id>, then prune")
	fmt.Println("  drop them:         kastl backups prune --all  (or --older-than 30d)")
}

// parseAge parses a duration that also accepts days, e.g. 30d, 1d12h or 90m. Empty is 0.
func parseAge(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	var days time.Duration
	before, after, ok := strings.Cut(s, "d")
	if ok {
		n, err := strconv.Atoi(before)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("invalid duration %q (e.g. 30d, 12h)", s)
		}
		days = time.Duration(n) * 24 * time.Hour
		s = after
		if s == "" {
			return days, nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid duration %q (e.g. 30d, 12h)", s)
	}
	return days + d, nil
}
