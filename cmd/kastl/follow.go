package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/gitsync"
	"github.com/kastl-dev/kastl/internal/sshcfg"
	"github.com/kastl-dev/kastl/internal/termsafe"
	"github.com/kastl-dev/kastl/internal/tui"
)

// flagSwitch is the push flag that also checks the pushed branch out in the VM.
const flagSwitch = "switch"

// The answers of switchGuestScript.
const (
	// guestSwitched: the VM had another branch checked out and has the pushed one now.
	guestSwitched = "switched"
	// guestOnBranch: the VM has the pushed branch checked out already.
	guestOnBranch = "current"
	// guestDirty: the VM has uncommitted changes to tracked files.
	guestDirty = "dirty"
	// guestUnmerged: the VM's branch has commits the pushed branch lacks.
	guestUnmerged = "unmerged"
	// guestDetached: the VM has no branch checked out.
	guestDetached = "detached"
)

// mergeCandidates returns the VM branches the current host branch can be fast-forwarded
// to (tui.VMInfo.MergeCandidates: vm/<current> if it has commits to review, then the VM
// branches the host has no branch for and that do not diverge), and the number of VM
// branches that were not checked.
func mergeCandidates(ctx context.Context, repo gitsync.Repo, current string) ([]string, int) {
	info := tui.VMInfo{Branch: current}
	if repo.HasRemoteBranch(ctx, current) {
		incoming, _, err := repo.Divergence(ctx, current)
		if err == nil {
			info.Incoming = incoming
		}
	}
	unchecked := 0
	// Best effort: none on errors.
	info.OtherBranches, unchecked, _ = otherVMBranchesUpTo(ctx, repo, current, maxBranchesChecked)
	return info.MergeCandidates(), unchecked
}

// soleMergeBranch returns the VM branch 'kastl merge' without a branch argument takes
// instead of vm/<current> when that has nothing new: the only VM branch with commits the
// host lacks that the current branch can be fast-forwarded to, like m in 'kastl ui'. "" if
// vm/<current> has commits to review, if there is no such branch or more than one (the
// user has to name it), or if not every VM branch was checked.
func soleMergeBranch(ctx context.Context, repo gitsync.Repo, current string) string {
	candidates, unchecked := mergeCandidates(ctx, repo, current)
	if len(candidates) != 1 || unchecked > 0 || candidates[0] == current {
		return ""
	}
	return candidates[0]
}

// switchTarget returns the branch 'kastl push --switch' checks out in the VM: the one
// pushed branch (the current one without arguments), which must be a host branch.
func switchTarget(ctx context.Context, repo gitsync.Repo, branches []string, force bool) (string, error) {
	switch {
	case force:
		return "", errors.New("--switch cannot be combined with --force (a recreated VM repository has the current branch checked out)")
	case len(branches) > 1:
		return "", errors.New("--switch needs a single branch: the VM can have only one checked out")
	}
	if len(branches) == 0 {
		return repo.CurrentBranch(ctx)
	}
	if !repo.HasLocalBranch(ctx, branches[0]) {
		return "", fmt.Errorf("--switch needs a branch of the host, %q is none", branches[0])
	}
	return branches[0], nil
}

// switchGuestScript returns a guest shell script that checks the branch out in the VM
// repository rel (relative to the guest home) if that loses and hides nothing: the VM has
// a branch checked out, no uncommitted changes to tracked files and every commit of its
// branch is in the target. Untracked files do not count: a switch leaves them alone, and
// git refuses it if the target would overwrite one. The VM's branch is kept. It prints one
// of the guest* answers and, on a second line, the branch the VM had checked out. Running
// it again after a switch answers guestOnBranch, so it is idempotent (sshGuest.Run may
// retry).
func switchGuestScript(rel, branch string) string {
	target := config.ShellQuote(branch)
	return "cd " + config.ShellQuote(rel) + " || exit 1\n" +
		"current=$(git symbolic-ref --quiet --short HEAD) || { echo " + guestDetached + "; exit 0; }\n" +
		"answer() { printf '%s\\n%s\\n' \"$1\" \"$current\"; exit 0; }\n" +
		"[ \"$current\" != " + target + " ] || answer " + guestOnBranch + "\n" +
		"changes=$(git status --porcelain --untracked-files=no) || exit 1\n" +
		"[ -z \"$changes\" ] || answer " + guestDirty + "\n" +
		"git merge-base --is-ancestor HEAD refs/heads/" + target + " || answer " + guestUnmerged + "\n" +
		"git switch --quiet " + target + " >&2 || exit 1\n" +
		"answer " + guestSwitched + "\n"
}

// guestSwitchResult turns the answer of switchGuestScript (untrusted) for the pushed
// branch into the message to print, or into the reason why the VM was not switched.
func guestSwitchResult(out, branch string) (string, error) {
	answer, from, _ := strings.Cut(strings.TrimSpace(out), "\n")
	from = termsafe.Line(strings.TrimSpace(from)) // From the VM.
	target := termsafe.Line(branch)
	switch strings.TrimSpace(answer) {
	case guestSwitched:
		return fmt.Sprintf("The VM switched from %s to %s (%s is kept in the VM).", from, target, from), nil
	case guestOnBranch:
		return fmt.Sprintf("The VM has %s checked out.", target), nil
	case guestDirty:
		return "", fmt.Errorf("pushed, but the VM was not switched: it has uncommitted changes on %s (commit or stash them there, "+
			"then run 'kastl push --switch' again)", from)
	case guestUnmerged:
		return "", fmt.Errorf("pushed, but the VM was not switched: its branch %s has commits that %s lacks "+
			"('kastl fetch' shows them, 'kastl merge %s' takes them)", from, target, from)
	case guestDetached:
		return "", fmt.Errorf("pushed, but the VM was not switched: it has no branch checked out (switch it with 'git switch %s' in 'kastl shell')",
			target)
	default:
		return "", fmt.Errorf("pushed, but the VM did not tell whether it switched to %s (check with 'git status' in 'kastl shell')", target)
	}
}

// switchGuest checks the pushed branch out in the VM (switchGuestScript) and reports what
// happened.
func (w *workspace) switchGuest(ctx context.Context, host sshcfg.Host, branch string) error {
	rel := gitsync.GuestRelPath(gitsync.RepoName(w.Dir))
	out, err := sshGuest{host: host}.Run(ctx, switchGuestScript(rel, branch))
	if err != nil {
		return fmt.Errorf("pushed, but switching the VM to %s failed: %w", termsafe.Line(branch), err)
	}
	message, err := guestSwitchResult(out, branch)
	if err != nil {
		return err
	}
	fmt.Println(message)
	return nil
}

// pushAndSwitch pushes the host branch into the VM and checks it out there (switchGuest),
// like 'kastl push --switch <branch>'.
func (w *workspace) pushAndSwitch(ctx context.Context, host sshcfg.Host, repo gitsync.Repo, branch string) error {
	// Also after a failed push, which may have changed refs. Runs before the caller's cancel.
	defer refreshGuestRepoStatus(ctx, w)
	err := repo.Push(ctx, []string{branch})
	if err != nil {
		return err
	}
	return w.switchGuest(ctx, host, branch)
}

// switchHint tells how to bring a VM that still works on the merged branch to the host
// branch the commits were merged into.
func switchHint(current string) string {
	return fmt.Sprintf("The VM still has the merged branch checked out: 'kastl push --switch' pushes %s and switches the VM to it.",
		termsafe.Line(current))
}

// followMerge runs after the VM branch merged was merged into the other host branch
// current: if the VM still has merged checked out, its next commits would land on a branch
// the host does not have again. It offers to push current and switch the VM to it (ask),
// or prints how to. Best effort: the merge succeeded, so failures to find out are silent
// and a failed push or switch is reported without failing the merge.
func (w *workspace) followMerge(ctx context.Context, repo gitsync.Repo, current, merged string, ask bool) {
	if merged == current || repo.RemoteURL == "" { // Nothing to follow, or the VM does not run.
		return
	}
	guest, err := repo.GuestBranch(ctx)
	if err != nil || guest != merged {
		return
	}
	if !ask {
		fmt.Println(switchHint(current))
		return
	}
	err = confirm(fmt.Sprintf("The VM still works on %s. Push %s into the VM and switch it there (%s is kept)?",
		termsafe.Line(merged), termsafe.Line(current), termsafe.Line(merged)))
	if err != nil {
		fmt.Println(switchHint(current))
		return
	}
	host, err := w.sshHost()
	if err == nil {
		err = w.pushAndSwitch(ctx, host, repo, current)
	}
	if err != nil {
		fmt.Println("Not switched: " + termsafe.Line(err.Error()))
	}
}
