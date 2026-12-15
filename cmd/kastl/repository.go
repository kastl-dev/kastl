package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/agentclient"
	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/gitsync"
	"github.com/kastl-dev/kastl/internal/review"
	"github.com/kastl-dev/kastl/internal/sshcfg"
	"github.com/kastl-dev/kastl/internal/state"
	"github.com/kastl-dev/kastl/internal/termsafe"
	"github.com/kastl-dev/kastl/internal/tui"
)

const (
	flagStat        = "stat"
	flagYes         = "yes"
	flagInteractive = "interactive"
	flagPlain       = "plain"
)

// registerSync adds the push and fetch commands.
func registerSync(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "push",
		Help:      "push host commits into the VM repository (default: current branch)",
		HelpGroup: groupRepository,
		Args: func(a *grumble.Args) {
			a.StringList("branches", "branches to push", grumble.Default([]string{}))
		},
		Flags: func(f *grumble.Flags) {
			f.Bool("f", flagForce, false, "recreate the VM repository from the host, like a new 'kastl start'")
			f.Bool("y", flagYes, false, "do not ask for confirmation (with --force)")
			f.Bool("s", flagSwitch, false, "also check the pushed branch out in the VM, if the VM has no uncommitted changes "+
				"and its branch is merged (that branch is kept)")
		},
		Run: func(c *grumble.Context) error {
			ws, host, _, err := loadRunning(vmFlag(c))
			if err != nil {
				return err
			}

			ctx, cancel := signalContext()
			defer cancel()

			repo := ws.hostRepo(host)
			err = repo.EnsureRemote(ctx)
			if err != nil {
				return err
			}
			// Also after a recreate or a failed push, which may have changed refs too. Runs
			// before the deferred cancel.
			defer refreshGuestRepoStatus(ctx, ws)

			branches := c.Args.StringList("branches")
			switchTo := ""
			if c.Flags.Bool(flagSwitch) {
				switchTo, err = switchTarget(ctx, repo, branches, c.Flags.Bool(flagForce))
				if err != nil {
					return err
				}
			}
			if c.Flags.Bool(flagForce) {
				err = ws.recreateGuestRepo(ctx, host, c.Flags.Bool(flagYes))
				if err != nil || len(branches) == 0 {
					return err
				}
			}
			err = repo.Push(ctx, branches)
			if err != nil {
				return err
			}
			if switchTo != "" {
				return ws.switchGuest(ctx, host, switchTo)
			}
			noteGuestBranch(ctx, repo, branches)
			return nil
		},
	})

	app.AddCommand(&grumble.Command{
		Name:      "fetch",
		Help:      "fetch VM commits into the remote-tracking branches vm/*",
		HelpGroup: groupRepository,
		Run: func(c *grumble.Context) error {
			ws, host, _, err := loadRunning(vmFlag(c))
			if err != nil {
				return err
			}

			ctx, cancel := signalContext()
			defer cancel()

			repo := ws.hostRepo(host)
			err = repo.EnsureRemote(ctx)
			if err != nil {
				return err
			}
			err = repo.Fetch(ctx)
			if err != nil {
				return err
			}

			branch, err := repo.CurrentBranch(ctx)
			if err != nil {
				return err
			}
			return printNewInVM(ctx, repo, branch)
		},
	})
}

// noteGuestBranch tells after a push when the VM has another branch checked out than
// the pushed ones (the current branch if pushed is empty): the push updated the VM
// repository, but the VM keeps working on its branch, e.g. one the host merged and
// deleted meanwhile. Best effort, the push succeeded.
func noteGuestBranch(ctx context.Context, repo gitsync.Repo, pushed []string) {
	if len(pushed) == 0 {
		current, err := repo.CurrentBranch(ctx)
		if err != nil {
			return
		}
		pushed = []string{current}
	}
	for _, branch := range pushed {
		if !repo.HasLocalBranch(ctx, branch) {
			return // A commit or refspec: what the VM should have checked out is unclear.
		}
	}
	guest, err := repo.GuestBranch(ctx)
	if err != nil {
		return
	}
	note := guestBranchNote(guest, pushed, repo.HasLocalBranch(ctx, guest))
	if note != "" {
		fmt.Println(note)
	}
}

// guestBranchNote returns the note of noteGuestBranch for the guest's checked out branch
// guest (untrusted, "" if unknown or detached) after pushing the branches pushed; onHost
// tells whether the host has a branch of that name. "" if the VM has a pushed branch out.
func guestBranchNote(guest string, pushed []string, onHost bool) string {
	if guest == "" || slices.Contains(pushed, guest) {
		return ""
	}
	name := termsafe.Line(guest) // From the VM.
	target := termsafe.Line(pushed[0])
	if onHost {
		return fmt.Sprintf("Note: the VM has branch %s checked out, so it keeps working there; the pushed %s is in the VM "+
			"repository but not checked out. Switch the VM with 'kastl push --switch %s' (if %s is merged into it and the VM "+
			"has no uncommitted changes) or 'git switch %s' ('kastl shell'), or push %s with 'kastl push %s'.",
			name, target, target, name, target, name, name)
	}
	return fmt.Sprintf("Note: the VM has branch %s checked out, which the host does not have (merged and deleted?), "+
		"so it keeps working there; the pushed %s is not checked out in the VM. 'kastl fetch' shows commits on %s that the "+
		"host lacks ('kastl merge %s' takes them); then switch the VM with 'kastl push --switch %s', or with "+
		"'git switch %s' ('kastl shell').",
		name, target, displayRef(guest), name, target, target)
}

// Limits of what 'kastl fetch' and the hints list: the VM chooses the number of branches
// and commits.
const (
	maxBranchesChecked  = 50
	maxCommitsPerBranch = 10
	maxBranchesInHint   = 5
)

// printNewInVM reports the fetched VM commits that are new to the host: those on the
// current host branch first, then those on every other VM branch. The VM often works on
// another branch than the host has checked out (the host switched branches, or merged and
// deleted the branch the VM still works on); reporting only vm/<current> would hide that
// work.
func printNewInVM(ctx context.Context, repo gitsync.Repo, current string) error {
	incoming, err := repo.Incoming(ctx, current)
	if err != nil {
		return err
	}
	switch {
	case len(incoming) > 0:
		fmt.Printf("%d new commit(s) on %s:\n", len(incoming), displayRef(current))
		printCommits(incoming, 0)
		fmt.Println("Review with 'kastl diff', merge with 'kastl merge'.")
	case repo.HasRemoteBranch(ctx, current):
		fmt.Printf("No new commits on %s.\n", displayRef(current))
	default:
		fmt.Printf("The VM has no branch %s.\n", termsafe.Line(current))
	}

	found, unchecked, err := repo.NewInVM(ctx, current, maxBranchesChecked)
	if err != nil {
		return err
	}
	for _, b := range found {
		if b.Branch == current {
			continue
		}
		fmt.Printf("\n%d commit(s) only in the VM on %s:\n", len(b.Commits), displayRef(b.Branch))
		printCommits(b.Commits, maxCommitsPerBranch)
		fmt.Println(otherBranchAdvice(ctx, repo, current, b.Branch))
	}
	if unchecked > 0 {
		fmt.Printf("\n%d more VM branch(es) not checked ('git branch -r --list %s/*' lists them).\n", unchecked, gitsync.RemoteName)
	}
	return nil
}

// printCommits prints one-line commit summaries from the VM, at most limit (all if 0).
func printCommits(commits []string, limit int) {
	for i, line := range commits {
		if limit > 0 && i == limit {
			fmt.Printf("  … and %d more\n", len(commits)-limit)
			return
		}
		fmt.Println("  " + termsafe.Line(line))
	}
}

// otherBranchAdvice tells how to review and merge the VM branch while the host has the
// branch current checked out. 'kastl merge <branch>' fast-forwards the current branch.
func otherBranchAdvice(ctx context.Context, repo gitsync.Repo, current, branch string) string {
	name := termsafe.Line(branch) // From the VM.
	if repo.HasLocalBranch(ctx, branch) {
		return fmt.Sprintf("Review with 'kastl log %s'; merge with 'git switch %s', then 'kastl merge'.", name, name)
	}
	cur := termsafe.Line(current)
	if !repo.FastForwards(ctx, branch) {
		// 'kastl merge <branch>' would show the commits and then fail.
		return fmt.Sprintf("No host branch %s, and it is not based on your %s (diverged): 'kastl push' puts %s into the VM "+
			"as host/%s; rebase %s onto it there, then 'kastl merge %s'.", name, cur, cur, cur, name, name)
	}
	return fmt.Sprintf("No host branch %s: review with 'kastl log %s', fast-forward %s to it with 'kastl merge %s'.",
		name, name, cur, name)
}

// otherBranchesHint returns a note on VM branches other than current with commits only in
// the VM, or "" if there are none. For log, diff and merge without a branch argument when
// vm/<current> has nothing to review: the VM may work on another branch.
func otherBranchesHint(ctx context.Context, repo gitsync.Repo, current string) string {
	found, _, err := repo.NewInVM(ctx, current, maxBranchesChecked)
	if err != nil {
		return "" // Only a hint.
	}
	var lines []string
	for _, b := range found {
		if b.Branch == current {
			continue
		}
		if len(lines) == maxBranchesInHint {
			lines = append(lines, "  …")
			break
		}
		lines = append(lines, fmt.Sprintf("  %s, %d commit(s). %s", displayRef(b.Branch), len(b.Commits),
			otherBranchAdvice(ctx, repo, current, b.Branch)))
	}
	if len(lines) == 0 {
		return ""
	}
	return "Other VM branches have commits only in the VM:\n" + strings.Join(lines, "\n")
}

// refreshGuestRepoStatusTimeout bounds the wait for the fresh guest status after a push:
// the agent reads the working tree status for at most 3 s.
const refreshGuestRepoStatusTimeout = 5 * time.Second

// refreshGuestRepoStatus makes the agent read the guest repository again and replace its
// cached status, so the scan of 'kastl ui' after a push sees the pushed branches and tags
// instead of a status cached before. Best effort, also after a failed push (it may have
// changed some refs): without it the UI catches up within its cache age.
func refreshGuestRepoStatus(ctx context.Context, ws *workspace) {
	ctx, cancel := context.WithTimeout(ctx, refreshGuestRepoStatusTimeout)
	defer cancel()
	_, _ = agentclient.New(ws.Paths.VsockSocket()).FreshRepoStatus(ctx) // Only a cache refresh.
}

// registerReview adds the review commands for commits made in the VM: log, diff and merge.
func registerReview(app *grumble.App) {
	branchArg := func(a *grumble.Args) {
		a.String("branch", "branch in the VM (default: current branch)", grumble.Default(""))
	}

	app.AddCommand(&grumble.Command{
		Name:      "log",
		Help:      "show commits that exist only in the VM (fetches first if the VM runs)",
		HelpGroup: groupRepository,
		Args:      branchArg,
		Run: func(c *grumble.Context) error {
			ws, err := loadWorkspace(vmFlag(c))
			if err != nil {
				return err
			}
			ctx, cancel := signalContext()
			defer cancel()

			repo, err := ws.fetchIfRunning(ctx)
			if err != nil {
				return err
			}
			src, err := reviewSource(ctx, repo, ws.Dir, c.Args.String("branch"))
			if err != nil {
				return err
			}
			noteOtherBranches(ctx, repo, c.Args.String("branch"), src.Head)
			raw, err := src.LogGraph(ctx)
			if err != nil {
				return err
			}
			return page(ctx, ws.Dir, review.RenderLog(raw, useColor()))
		},
	})

	app.AddCommand(&grumble.Command{
		Name:      "diff",
		Help:      "show the changes made in the VM for review (fetches first if the VM runs)",
		HelpGroup: groupRepository,
		Args:      branchArg,
		Flags: func(f *grumble.Flags) {
			f.Bool("s", flagStat, false, "only show changed files (diffstat)")
		},
		Run: func(c *grumble.Context) error {
			ws, err := loadWorkspace(vmFlag(c))
			if err != nil {
				return err
			}
			ctx, cancel := signalContext()
			defer cancel()

			repo, err := ws.fetchIfRunning(ctx)
			if err != nil {
				return err
			}
			src, err := reviewSource(ctx, repo, ws.Dir, c.Args.String("branch"))
			if err != nil {
				return err
			}
			noteOtherBranches(ctx, repo, c.Args.String("branch"), src.Head)
			stat := c.Flags.Bool(flagStat)
			raw, err := src.UnifiedDiff(ctx, stat)
			if err != nil {
				return err
			}
			if stat {
				return page(ctx, ws.Dir, review.RenderStat(raw, useColor()))
			}
			return page(ctx, ws.Dir, review.RenderDiff(raw, useColor()))
		},
	})

	app.AddCommand(&grumble.Command{
		Name:      "merge",
		Help:      "fetch VM commits, review them (interactive UI in a terminal) and fast-forward the current branch",
		HelpGroup: groupRepository,
		Args:      branchArg,
		Flags: func(f *grumble.Flags) {
			f.Bool("y", flagYes, false, "do not ask for confirmation (text summary, implies --plain)")
			f.Bool("i", flagInteractive, false, "review in the interactive diff UI (default in a terminal)")
			f.Bool("", flagPlain, false, "print a text summary and ask instead of opening the review UI")
		},
		Run: func(c *grumble.Context) error {
			interactive, err := mergeInteractive(c.Flags.Bool(flagInteractive), c.Flags.Bool(flagPlain),
				c.Flags.Bool(flagYes), stdinIsTerminal() && stdoutIsTerminal())
			if err != nil {
				return err
			}
			ws, err := loadWorkspace(vmFlag(c))
			if err != nil {
				return err
			}
			ctx, cancel := signalContext()
			defer cancel()
			return ws.merge(ctx, c.Args.String("branch"), c.Flags.Bool(flagYes), interactive)
		},
	})
}

// mergeInteractive decides whether 'kastl merge' opens the review UI: by default in a
// terminal, never with --plain or -y (scripts, pipes), always with -i.
func mergeInteractive(interactive, plain, yes, terminal bool) (bool, error) {
	switch {
	case interactive && (plain || yes):
		return false, errors.New("-i cannot be combined with --plain or -y")
	case interactive:
		return true, nil
	case plain || yes:
		return false, nil
	default:
		return terminal, nil
	}
}

// merge fetches (if the VM runs), summarizes incoming changes, warns about sensitive
// files and fast-forwards the current branch to vm/<branch> after confirmation.
// The commits are pinned before the summary, so exactly what was shown gets merged.
func (w *workspace) merge(ctx context.Context, branchArg string, yes, interactive bool) error {
	repo, err := w.fetchIfRunning(ctx)
	if err != nil {
		return err
	}

	current, err := repo.CurrentBranch(ctx)
	if err != nil {
		return err
	}
	// Without an argument and with nothing new on vm/<current>, the one VM branch that
	// can be merged is meant, like m in 'kastl ui': the VM often works on a branch the
	// host does not have. It is named here, in the summary and in the confirmation.
	sole := ""
	if branchArg == "" {
		sole = soleMergeBranch(ctx, repo, current)
	}
	if sole != "" {
		fmt.Printf("Nothing new on %s; taking %s, the only VM branch with commits the host lacks (the host has no branch %s).\n",
			displayRef(current), displayRef(sole), termsafe.Line(sole))
		branchArg = sole
	}
	branch, err := resolveVMBranch(ctx, repo, branchArg)
	if err != nil {
		return err
	}
	ref := displayRef(branch)

	base, head, err := pinReview(ctx, repo, branch)
	if err != nil {
		return err
	}

	incoming, err := repo.IncomingCommits(ctx, head)
	if err != nil {
		return err
	}
	if len(incoming) == 0 {
		fmt.Printf("%s is up to date with %s.\n", current, ref)
		if branchArg == "" {
			hint := otherBranchesHint(ctx, repo, current)
			if hint != "" {
				fmt.Println(hint)
			}
		}
		return nil
	}

	if interactive {
		merged, err := reviewAndMerge(ctx, repo, w.Dir, current, branch, base, head)
		if err != nil || !merged {
			return err
		}
		w.followMerge(ctx, repo, current, branch, true)
		return nil
	}

	// The files and what makes them sensitive come from the same source as in the
	// interactive review (⚠ there): host-evaluated paths, symlinks, submodules,
	// executables and binaries.
	source := review.Source{Dir: w.Dir, Base: base, Head: head, SensitivePaths: projectSensitivePaths(w.Dir)}
	files, err := source.Files(ctx, "")
	if err != nil {
		return err
	}

	fmt.Printf("%d commit(s) from %s, %d file(s) changed:\n", len(incoming), ref, len(files))
	for _, line := range incoming {
		fmt.Println("  " + termsafe.Line(line))
	}

	sensitive := sensitiveFileLines(files)
	if len(sensitive) > 0 {
		fmt.Println("\nWARNING: the VM changed files that can take effect on the host (executed or evaluated")
		fmt.Println("there, symlinks, submodules, executables, binaries).")
		fmt.Println("Review them carefully before merging ('kastl diff' shows all changes):")
		for _, line := range sensitive {
			fmt.Println("  " + line)
		}
	}

	if !yes {
		err = confirm(fmt.Sprintf("\nFast-forward %s to %s (%s)?", current, ref, shortHash(head)))
		if err != nil {
			return err
		}
	}

	err = repo.MergeFastForward(ctx, current, base, head)
	if err != nil {
		return err
	}
	fmt.Printf("Merged. Push from the host as usual, e.g. 'git push'.\n")
	// With -y nothing is asked: the hint names the command.
	w.followMerge(ctx, repo, current, branch, !yes)
	return nil
}

// sensitiveFileLines returns one line per sensitive file of a review, safe for the terminal:
// its path (a rename with the old one) and the reasons.
func sensitiveFileLines(files []review.File) []string {
	var lines []string
	for _, file := range files {
		if !file.IsSensitive() {
			continue
		}
		name := termsafe.Line(file.Path)
		if file.OldPath != "" {
			name = termsafe.Line(file.OldPath) + " → " + name
		}
		lines = append(lines, name+" ("+strings.Join(file.Sensitive, ", ")+")")
	}
	return lines
}

// fetchIfRunning fetches the VM commits into vm/* if the VM runs. Otherwise the last
// fetched state is used. It returns the repository to work with.
func (w *workspace) fetchIfRunning(ctx context.Context) (gitsync.Repo, error) {
	pid, err := w.runningPID()
	if err != nil {
		return gitsync.Repo{}, err
	}
	if pid == 0 {
		fmt.Fprintln(os.Stderr, "VM is not running, using the last fetched state.")
		return gitsync.Repo{Dir: w.Dir, Output: os.Stderr}, nil
	}

	host, err := w.sshHost()
	if err != nil {
		return gitsync.Repo{}, err
	}
	repo := w.hostRepo(host)
	err = repo.EnsureRemote(ctx)
	if err != nil {
		return gitsync.Repo{}, err
	}
	err = repo.Fetch(ctx)
	if err != nil {
		return gitsync.Repo{}, err
	}
	return repo, nil
}

// pinReview resolves HEAD and vm/<branch> to commit hashes. Reviews and merges use the
// hashes, so a concurrent fetch moving vm/<branch> cannot sneak in unreviewed commits.
func pinReview(ctx context.Context, repo gitsync.Repo, branch string) (string, string, error) {
	base, err := repo.ResolveCommit(ctx, "HEAD")
	if err != nil {
		return "", "", err
	}
	head, err := repo.ResolveCommit(ctx, gitsync.RemoteRef(branch))
	if err != nil {
		return "", "", err
	}
	return base, head, nil
}

// displayRef returns the short, human-readable name of a VM branch, e.g. vm/master,
// safe for the terminal: branch names come from the VM and may contain bidi characters.
// Only for display, never as a git argument.
func displayRef(branch string) string {
	return termsafe.Line(gitsync.RemoteName + "/" + branch)
}

// shortHash abbreviates a commit hash for display.
func shortHash(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

// resolveVMBranch returns the requested branch or the current branch, and ensures
// that vm/<branch> has been fetched.
func resolveVMBranch(ctx context.Context, repo gitsync.Repo, branch string) (string, error) {
	if branch == "" {
		current, err := repo.CurrentBranch(ctx)
		if err != nil {
			return "", err
		}
		branch = current
	}
	if !repo.HasRemoteBranch(ctx, branch) {
		err := fmt.Errorf("%s not found; start the VM or run 'kastl fetch'", displayRef(branch))
		hint := otherBranchesHint(ctx, repo, branch)
		if hint != "" {
			// The host may be on a branch the VM never had, e.g. after merging and
			// deleting the branch the VM works on.
			err = fmt.Errorf("%w\n%s", err, hint)
		}
		return "", err
	}
	return branch, nil
}

// noteOtherBranches prints the hint on other VM branches to stderr when log or diff ran
// without a branch argument and vm/<current> has nothing new (head is in HEAD).
func noteOtherBranches(ctx context.Context, repo gitsync.Repo, branchArg, head string) {
	if branchArg != "" {
		return
	}
	incoming, err := repo.IncomingCommits(ctx, head)
	if err != nil || len(incoming) > 0 {
		return
	}
	current, err := repo.CurrentBranch(ctx)
	if err != nil {
		return
	}
	hint := otherBranchesHint(ctx, repo, current)
	if hint != "" {
		fmt.Fprintln(os.Stderr, hint)
	}
}

// reviewSource resolves the VM branch and pins HEAD and vm/<branch> to commit hashes for
// log and diff.
func reviewSource(ctx context.Context, repo gitsync.Repo, dir, branch string) (review.Source, error) {
	branch, err := resolveVMBranch(ctx, repo, branch)
	if err != nil {
		return review.Source{}, err
	}
	base, head, err := pinReview(ctx, repo, branch)
	if err != nil {
		return review.Source{}, err
	}
	return review.Source{Dir: dir, Base: base, Head: head, SensitivePaths: projectSensitivePaths(dir)}, nil
}

// useColor reports whether output for the terminal should be colored.
func useColor() bool {
	return stdoutIsTerminal() && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

// page writes already neutralized text to stdout, through git's pager if stdout is a
// terminal. The text never contains guest control sequences, so the pager's settings
// (e.g. LESS=-r) do not matter for safety.
func page(ctx context.Context, dir, text string) error {
	pager := ""
	if stdoutIsTerminal() && text != "" {
		out, err := exec.CommandContext(ctx, "git", "-C", dir, "var", "GIT_PAGER").Output()
		if err == nil {
			pager = strings.TrimSpace(string(out))
		}
	}
	if pager == "" || pager == "cat" {
		_, err := os.Stdout.WriteString(text)
		return err
	}

	cmd := exec.CommandContext(ctx, "sh", "-c", pager)
	cmd.Stdin = strings.NewReader(text)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	// The same defaults as git: quit if one screen, raw colors, no init sequence.
	if os.Getenv("LESS") == "" {
		cmd.Env = append(cmd.Env, "LESS=FRX")
	}
	if os.Getenv("LV") == "" {
		cmd.Env = append(cmd.Env, "LV=-c")
	}
	err := cmd.Run()
	if err != nil {
		return fmt.Errorf("run pager %q: %w", pager, err)
	}
	return nil
}

// reviewAndMerge shows the interactive review of base..head and fast-forwards to head
// if the user confirms. It reports whether it merged.
func reviewAndMerge(ctx context.Context, repo gitsync.Repo, dir, current, branch, base, head string) (bool, error) {
	ref := displayRef(branch)
	model, err := tui.NewMergeReview(review.Source{Dir: dir, Base: base, Head: head, SensitivePaths: projectSensitivePaths(dir)},
		fmt.Sprintf("merge · %s ← %s (%s)", current, ref, shortHash(head)))
	if err != nil {
		return false, err
	}

	merge, err := tui.Run(model)
	if err != nil {
		return false, err
	}
	if !merge {
		fmt.Println("Not merged.")
		return false, nil
	}

	err = repo.MergeFastForward(ctx, current, base, head)
	if err != nil {
		return false, err
	}
	fmt.Printf("Merged %s into %s. Push from the host as usual, e.g. 'git push'.\n", ref, current)
	return true, nil
}

// recreateGuestRepo replaces the repository in the VM with a fresh copy of the host
// repository, like the first 'kastl start': the VM repository is deleted, recreated, the
// current branch is pushed (including LFS objects) and run.onCreate runs again.
// VM-only commits stay available on the host as vm/<branch> until the next 'kastl fetch'.
//
// The VM may commit or change files while the confirmation prompt is open. With the VM
// lock held, the VM state is therefore fetched and inspected again before anything is
// deleted; if it differs from what was shown, nothing is changed and the command has to
// run again. Compared are the commits, the list of uncommitted files and a fingerprint of
// their content (worktreeFingerprintScript), so a file edited again after it was listed is
// noticed too. What the VM changes between this last check and the deletion (one SSH round
// trip) is not covered.
func (w *workspace) recreateGuestRepo(ctx context.Context, host sshcfg.Host, yes bool) (err error) {
	repo := w.hostRepo(host)
	guest := sshGuest{host: host}
	rel := gitsync.GuestRelPath(gitsync.RepoName(w.Dir))

	var shown *guestRepoSnapshot
	if !yes {
		snapshot, err := w.inspectGuestRepo(ctx, repo, guest, rel)
		if err != nil {
			return err
		}
		printGuestRepoLoss(rel, snapshot)
		err = confirm("Continue?")
		if err != nil {
			return err
		}
		shown = &snapshot
	}

	lock, err := w.Paths.LockVM()
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, lock.Release())
	}()
	err = w.requireClaimed()
	if err != nil {
		return err
	}

	snapshot, err := w.inspectGuestRepo(ctx, repo, guest, rel)
	if err != nil {
		return err
	}
	if shown == nil {
		printGuestRepoLoss(rel, snapshot)
	} else if !shown.equal(snapshot) {
		return errors.New("the commits or uncommitted changes in the VM changed after they were shown (nothing was discarded; " +
			"new commits, if any, were fetched into vm/*): run 'kastl push --force' again to see what would be discarded")
	}

	stamp := time.Now().Format("20060102-150405")
	for _, branch := range snapshot.branches {
		ref, err := repo.Backup(ctx, branch, stamp)
		if err != nil {
			return err
		}
		fmt.Printf("Saved %s as %s (see 'kastl backups')\n", displayRef(branch), termsafe.Line(ref)) // Branch from the VM.
	}

	_, err = guest.Run(ctx, emptyRepoScript(rel))
	if err != nil {
		return fmt.Errorf("remove VM repository: %w", err)
	}
	// Forget copy and onCreate state, so setupRepo behaves like the first 'kastl start'.
	err = state.WriteJSON(w.Paths.GuestInfo(), state.GuestInfo{})
	if err != nil {
		return err
	}

	repoPath, err := w.setupRepo(ctx, host)
	if err != nil {
		return err
	}
	fmt.Printf("VM repository %s recreated from the host.\n", termsafe.Line(repoPath)) // Path reported by the guest.
	return nil
}

// guestRepoSnapshot is what a recreate of the VM repository discards.
type guestRepoSnapshot struct {
	// lost describes the VM-only commits and uncommitted changes, one per line (from the VM).
	lost []string
	// branches are the VM branches with commits missing on the host (to be backed up).
	branches []string
	// content is a fingerprint of the files and the index of the VM repository
	// (worktreeFingerprintScript): a file changed again after it was listed changes it.
	content string
}

// equal reports whether both snapshots discard the same.
func (s guestRepoSnapshot) equal(other guestRepoSnapshot) bool {
	return slices.Equal(s.lost, other.lost) && slices.Equal(s.branches, other.branches) && s.content == other.content
}

// printGuestRepoLoss shows what recreating the VM repository rel discards.
func printGuestRepoLoss(rel string, snapshot guestRepoSnapshot) {
	fmt.Printf("This recreates ~/%s in the VM from the host repository.\n", rel)
	if len(snapshot.lost) == 0 {
		fmt.Println("The VM has no commits or changes that are missing on the host.")
		return
	}
	fmt.Println("The following is discarded in the VM:")
	for _, line := range snapshot.lost {
		fmt.Println("  " + termsafe.Line(line))
	}
	if len(snapshot.branches) > 0 {
		fmt.Printf("VM-only commits are saved on the host under %s<time>/<branch>.\n", gitsync.BackupPrefix)
	}
}

// inspectGuestRepo fetches the VM repository rel and returns what exists only in the VM.
// The fetch saves the VM state on the host before it is deleted. No pruning: vm/* refs of
// a previously recreated (empty) VM repository must survive until they are backed up.
// Without the fetch, VM-only commits would be missing from the backup and deleted (with
// --yes even unseen), so a failure aborts. Only a missing VM repository has nothing to
// fetch. A VM branch that moved during the fetch is an error as well.
func (w *workspace) inspectGuestRepo(ctx context.Context, repo gitsync.Repo, guest sshGuest, rel string) (guestRepoSnapshot, error) {
	exists, err := guest.Run(ctx, "if [ -d "+config.ShellQuote(rel)+"/.git ]; then echo yes; fi")
	if err != nil {
		return guestRepoSnapshot{}, fmt.Errorf("check VM repository: %w", err)
	}
	if strings.TrimSpace(exists) == "yes" {
		err = repo.FetchKeep(ctx)
		if err != nil {
			return guestRepoSnapshot{}, fmt.Errorf("fetch the VM state before recreating: %w (nothing changed; "+
				"'kastl destroy' backs up what was fetched before if the VM repository is broken)", err)
		}
	}
	lost, branches, err := w.guestOnlyState(ctx, repo, guest, rel)
	if err != nil {
		return guestRepoSnapshot{}, err
	}

	// Last, so a commit made during the fetch or the inspection is noticed.
	out, err := guest.Run(ctx, "if [ -d "+config.ShellQuote(rel)+"/.git ]; then git -C "+config.ShellQuote(rel)+
		" for-each-ref '--format=%(objectname) %(refname:lstrip=2)' refs/heads; fi")
	if err != nil {
		return guestRepoSnapshot{}, fmt.Errorf("list VM branches: %w", err)
	}
	unfetched, err := repo.UnfetchedBranches(ctx, parseGuestHeads(out))
	if err != nil {
		return guestRepoSnapshot{}, err
	}
	if len(unfetched) > 0 {
		return guestRepoSnapshot{}, fmt.Errorf("VM branches changed during the fetch (%s; nothing changed in the VM): run the command again",
			displayRefs(unfetched))
	}

	content, err := guest.Run(ctx, worktreeFingerprintScript(rel))
	if err != nil {
		return guestRepoSnapshot{}, fmt.Errorf("check VM working tree: %w", err)
	}
	return guestRepoSnapshot{lost: lost, branches: branches, content: strings.TrimSpace(content)}, nil
}

// worktreeFingerprintScript returns a shell script that prints a fingerprint of the content
// of the working tree and of the index of the repository rel (relative to the guest home),
// nothing without a repository: the tree git would write for all files as they are (tracked,
// changed and untracked ones, not ignored ones; `git add -A` into a copy of the index, so
// only changed files are read and the index stays as it is) and the tree of the index (what
// is staged; "unmerged" during a merge). Trees that cannot be determined are "unknown" and
// compare equal: the list of uncommitted files is compared as well.
func worktreeFingerprintScript(rel string) string {
	dir := config.ShellQuote(rel)
	return "if [ -d " + dir + "/.git ]; then\n" +
		"cd " + dir + " || exit 1\n" +
		"tmp=$(mktemp -d) || exit 1\n" +
		"trap 'rm -rf \"$tmp\"' EXIT\n" +
		"index=$(git rev-parse --git-path index) && { [ ! -f \"$index\" ] || cp \"$index\" \"$tmp/index\"; } &&\n" +
		"worktree=$(GIT_INDEX_FILE=\"$tmp/index\" git add -A >/dev/null 2>&1 && GIT_INDEX_FILE=\"$tmp/index\" git write-tree 2>/dev/null) ||\n" +
		"worktree=unknown\n" +
		"staged=$(git write-tree 2>/dev/null) || staged=unmerged\n" +
		"echo \"$worktree $staged\"\n" +
		"fi\n"
}

// parseGuestHeads parses the "<hash> <branch>" lines of git for-each-ref in the guest into
// a map from branch to hash. Malformed lines are skipped; the result is only compared.
func parseGuestHeads(out string) map[string]string {
	heads := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		hash, name, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok && hash != "" && name != "" {
			heads[name] = hash
		}
	}
	return heads
}

// emptyRepoScript returns a guest shell script that deletes the content of the repository
// directory rel, but stays on its filesystem (-xdev): mounts inside the repository
// (virtiofs shares of host folders) and their content are left alone. A plain 'rm -rf'
// would delete host files through writable mounts and then fail on the busy mountpoint.
// Mountpoints and their parent directories remain; setupRepo initializes the repository
// around them, as on the first start of a VM with mounts. It fails if a file remains.
func emptyRepoScript(rel string) string {
	dir := config.ShellQuote(rel)
	return "set -e\n" +
		"[ -d " + dir + " ] || exit 0\n" +
		// Failures are reported by the check below, with the first remaining file.
		"find " + dir + " -xdev -mindepth 1 ! -type d -exec rm -f -- {} + 2>/dev/null || true\n" +
		// Busy mountpoints and their non-empty parents cannot be removed.
		"find " + dir + " -xdev -mindepth 1 -depth -type d -exec rmdir -- {} + 2>/dev/null || true\n" +
		"left=$(find " + dir + " -xdev -mindepth 1 ! -type d | head -n 1)\n" +
		"if [ -n \"$left\" ]; then echo \"cannot remove $left\" >&2; exit 1; fi\n"
}

// guestOnlyState lists what exists only in the VM: commits per VM branch that are not
// on the host branch of the same name, and uncommitted changes. It also returns the VM
// branches that have such commits (to be backed up).
func (w *workspace) guestOnlyState(ctx context.Context, repo gitsync.Repo, guest sshGuest, rel string) ([]string, []string, error) {
	var lost, withCommits []string

	branches, err := repo.RemoteBranches(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, branch := range branches {
		commits, err := repo.OnlyInVM(ctx, branch)
		if err != nil {
			return nil, nil, err
		}
		if len(commits) > 0 {
			withCommits = append(withCommits, branch)
		}
		for _, c := range commits {
			lost = append(lost, fmt.Sprintf("commit on %s: %s", branch, c))
		}
	}

	out, err := guest.Run(ctx, "if [ -d "+config.ShellQuote(rel)+"/.git ]; then git -C "+config.ShellQuote(rel)+" status --porcelain; fi")
	if err != nil {
		return nil, nil, fmt.Errorf("check VM working tree: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line != "" {
			lost = append(lost, "uncommitted: "+strings.TrimSpace(line))
		}
	}
	return lost, withCommits, nil
}

// projectSensitivePaths returns host paths of the project in dir that run on the host
// although the merge patterns do not cover them: the Containerfile, if it lies outside .kastl
// (build.containerfile), is built with network access on the host. Best effort: without a
// valid config there is nothing to add.
func projectSensitivePaths(dir string) []string {
	cfg, err := config.Load(dir)
	if err != nil {
		return nil
	}
	containerfile, err := cfg.ContainerfilePath(dir)
	if err != nil {
		return nil
	}
	return []string{containerfile}
}
