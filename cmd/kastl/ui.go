package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/agentclient"
	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/gitsync"
	"github.com/kastl-dev/kastl/internal/gpu"
	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/review"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/state"
	"github.com/kastl-dev/kastl/internal/termsafe"
	"github.com/kastl-dev/kastl/internal/tui"
	"github.com/kastl-dev/kastl/internal/version"
)

// registerUI adds the ui command.
func registerUI(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "ui",
		HelpGroup: groupOverview,
		Help:      "interactive overview of all VMs with actions and merge review",
		Flags: func(f *grumble.Flags) {
			f.String("", flagHost, "", "run the UI of another computer over SSH (a host of ~/.ssh/config)")
		},
		Run: func(c *grumble.Context) error {
			host := c.Flags.String(flagHost)
			if host != "" {
				return runRemoteUI(host)
			}

			self, err := os.Executable()
			if err != nil {
				return fmt.Errorf("locate kastl executable: %w", err)
			}
			opts := tui.Options{Version: version.String(), WithoutZed: sshSessionWithoutDisplay(os.Getenv),
				SelectVM: vmFlag(c), SelectWorkspace: currentWorkspace()}
			return tui.RunOverview(uiBackend{self: self, gpuModels: gpu.NewModelCache(gpu.RealHost()), hostStatus: newHostStatusCache(),
				otherBranches: newOtherBranchesCache()}, opts)
		},
	})
}

// currentWorkspace returns the canonical project folder containing the current directory,
// or "" outside a project: the UI selects its VM first.
func currentWorkspace() string {
	cwd, err := os.Getwd()
	if err != nil {
		return "" // Only a preselection: without it, the UI selects the first VM.
	}
	dir, err := config.FindWorkspace(cwd)
	if err != nil {
		return "" // Not in a project (or unreadable): nothing to preselect.
	}
	return state.CanonicalWorkspace(dir)
}

// flagHost names the SSH host whose UI 'kastl ui' shows.
const flagHost = "host"

// remoteUIScript starts the UI on the remote host. It runs in the login shell of the remote
// user, so that a kastl in ~/.local/bin is found (ssh runs commands in a non-login shell, whose
// PATH often lacks it). "$SHELL" -lc works in sh, bash, zsh and fish alike.
const remoteUIScript = `"$SHELL" -lc 'exec kastl ui'`

// commandNotFoundExit is the exit status of a shell for a command it cannot find.
const commandNotFoundExit = 127

// sshHostPattern matches what kastl passes to ssh as a host: an alias of ~/.ssh/config or
// [user@]host. It cannot start with '-' (ssh would read an option) and has no whitespace.
var sshHostPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@:%-]*$`)

// remoteUICommand returns the ssh command that shows the UI of host in this terminal.
func remoteUICommand(host string) (*exec.Cmd, error) {
	if !sshHostPattern.MatchString(host) {
		return nil, fmt.Errorf("invalid SSH host %q", host)
	}
	return exec.Command("ssh", "-t", "--", host, remoteUIScript), nil
}

// runRemoteUI shows the UI of host in this terminal. The UI, the VMs and the projects
// stay on host; only the terminal is here.
func runRemoteUI(host string) error {
	if !stdinIsTerminal() {
		return errors.New("kastl ui --host needs a terminal")
	}
	cmd, err := remoteUICommand(host)
	if err != nil {
		return err
	}
	err = runInteractive(cmd)
	var exitErr exitCodeError
	if errors.As(err, &exitErr) && exitErr.code == commandNotFoundExit {
		return fmt.Errorf("kastl not found on %s: it must be in the PATH of the login shell there", host)
	}
	return err
}

// sshSessionWithoutDisplay reports whether kastl runs in an SSH session without a forwarded
// display, where a GUI started here (Zed) would not appear on the user's screen.
func sshSessionWithoutDisplay(getenv func(string) string) bool {
	if getenv("SSH_CONNECTION") == "" && getenv("SSH_TTY") == "" {
		return false
	}
	return getenv("DISPLAY") == "" && getenv("WAYLAND_DISPLAY") == ""
}

// uiBackend connects the TUI with the kastl commands. Actions run the kastl binary itself,
// so the TUI behaves exactly like the CLI.
type uiBackend struct {
	// self is the kastl binary that runs the actions.
	self string
	// gpuModels describes the GPUs of VMs (address and model).
	gpuModels *gpu.ModelCache
	// hostStatus counts the uncommitted files of the project folders.
	hostStatus *hostStatusCache
	// otherBranches caches the VM branches with commits only in the VM per project.
	otherBranches *otherBranchesCache
}

const (
	// repoStatusMaxAgeSelected is the maximum age of the guest repository status of the
	// selected VM; the agent caches it, so frequent scans do not run git more often.
	repoStatusMaxAgeSelected = 10 * time.Second
	// repoStatusMaxAgeOther is the maximum age for the VMs that are not selected.
	repoStatusMaxAgeOther = time.Minute
)

// Scan implements tui.Backend.
func (uiBackend) Scan(context.Context) (*inventory.Inventory, error) {
	return scanInventory()
}

// Info implements tui.Backend. Every fact is best effort: on errors it stays unknown,
// because the overview must keep working for half-built or broken VMs.
func (b uiBackend) Info(ctx context.Context, vm inventory.VM, selected bool) tui.VMInfo {
	info := tui.UnknownVMInfo()
	for _, address := range vm.Resources.GPUs {
		info.GPUs = append(info.GPUs, b.gpuModels.Describe(address))
	}
	if vm.Workspace != "" && vm.State != inventory.StateOrphaned {
		repo := gitsync.Repo{Dir: vm.Workspace}
		branch, err := repo.CurrentBranch(ctx)
		if err == nil {
			info.Branch = branch
			info.Head, _ = repo.ResolveCommit(ctx, "refs/heads/"+branch) // Best effort: no push without it.
			if repo.HasRemoteBranch(ctx, branch) {
				incoming, outgoing, err := repo.Divergence(ctx, branch)
				if err == nil {
					info.Incoming, info.Outgoing = incoming, outgoing
				}
				if incoming > 0 {
					// Best effort: without the list, the details show only the count.
					info.NewCommits, _ = repo.LatestIncomingCommits(ctx, gitsync.RemoteRef(branch), tui.MaxNewCommits)
				}
			}
			info.OtherBranches, info.OtherBranchesUnchecked = b.otherBranches.get(ctx, repo, branch)
			upstream, err := repo.UpstreamStatus(ctx, branch)
			if err == nil {
				info.Upstream, info.PushRemote = upstream.Upstream, upstream.Remote
				info.Unpushed, info.Behind = upstream.Ahead, upstream.Behind
			}
		}
		if b.hostStatus != nil {
			maxAge := hostStatusMaxAgeOther
			if selected {
				maxAge = hostStatusMaxAgeSelected
			}
			// The wait has its own bound: ctx is shared by all facts of the VM, and a slow
			// git status must not leave the guest status and health below unknown.
			waitCtx, cancel := context.WithTimeout(ctx, hostStatusWait)
			info.HostDirty = b.hostStatus.Uncommitted(waitCtx, vm.Workspace, maxAge)
			cancel()
		}
		backups, err := repo.Backups(ctx)
		if err == nil {
			info.Backups = len(backups)
			for _, b := range backups {
				if !b.Redundant() {
					info.BackupsUnique++
				}
			}
		}

		if vm.Running() {
			repoInfo(ctx, vm, repo, selected, &info)
		} else {
			savedRepoInfo(ctx, vm, repo, &info)
		}

		// A missing or invalid repository config leaves mounts and forwards unknown; an
		// invalid override still yields the repository config.
		cfg, _, _, _ := config.LoadEffective(vm.Workspace, vm.Name)
		if cfg != nil {
			info.Mounts = mountInfos(cfg.Mounts, vm.Workspace)
			if !vm.Running() {
				info.Forwards = cfg.Network.ForwardPorts
			}
		}
	}

	port, err := vm.Paths.StoredSSHPort()
	if err == nil {
		info.SSHPort = port
	}
	if !vm.Running() {
		return info
	}

	// The daemon spec holds the ports the running VM actually listens on.
	var spec daemon.Spec
	err = state.ReadJSON(vm.Paths.DaemonSpec(), &spec)
	if err == nil {
		for _, fwd := range spec.Forwards {
			if fwd.GuestPort == sshGuestPort {
				info.SSHPort = fwd.HostPort
				continue
			}
			info.Forwards = append(info.Forwards, fwd.HostPort)
		}
	}
	// The PID file is written when the daemon starts.
	pidInfo, err := os.Stat(vm.Paths.PIDFile())
	if err == nil {
		info.Since = pidInfo.ModTime()
	}
	health, err := agentclient.New(vm.Paths.VsockSocket()).Health(ctx)
	if err == nil {
		info.Warnings = health.Warnings
	}
	// Mounts of 'kastl mount', as recorded by the daemon (host paths it accepted).
	runtimeMounts, err := daemon.ReadRuntimeMounts(vm.Paths.RuntimeMountsFile())
	if err == nil {
		for _, m := range runtimeMounts {
			info.Mounts = append(info.Mounts, tui.MountInfo{Source: m.Source, Target: m.Target,
				ReadOnly: true, Runtime: true, Name: m.Name})
		}
	}
	// Problems of the host side (crashed passt/virtiofsd) the guest cannot see.
	hostWarnings, err := daemon.ReadWarnings(vm.Paths.DaemonWarnings())
	if err == nil {
		info.Warnings = append(info.Warnings, hostWarnings...)
	}
	return info
}

// Command implements tui.Backend.
func (b uiBackend) Command(action string, vm *inventory.VM) (*exec.Cmd, error) {
	switch action {
	case tui.ActionPrune:
		return exec.Command(b.self, "prune", "-f"), nil
	case tui.ActionDryRun:
		return exec.Command(b.self, "prune", "-n"), nil
	}

	if vm == nil {
		return nil, tui.ErrNoVM
	}
	switch action {
	case tui.ActionShell:
		return exec.Command(b.self, "shell", vm.Name), nil
	case tui.ActionDestroy:
		// The TUI asked for the typed VM name already. The project folder is only the
		// working directory: a VM whose project is gone or unreachable is destroyed by ID.
		cmd := exec.Command(b.self, "--"+flagVM, vm.Name, "destroy", "-f")
		if isDir(vm.Workspace) {
			cmd.Dir = vm.Workspace
		}
		return cmd, nil
	case tui.ActionStart, tui.ActionStop, tui.ActionRestart, tui.ActionRecreate,
		tui.ActionFetch, tui.ActionPush, tui.ActionPushSwitch, tui.ActionZed, tui.ActionConfig:
		if vm.Workspace == "" {
			return nil, fmt.Errorf("VM %s has no project folder", vm.Name)
		}
		var args []string
		switch action {
		case tui.ActionConfig:
			args = []string{"config", "edit"}
		case tui.ActionRecreate:
			args = []string{"destroy", "-f", "--" + flagRecreate}
		case tui.ActionPushSwitch:
			args = []string{"push", "--" + flagSwitch}
		default:
			args = []string{action}
		}
		// The VM ID selects the VM explicitly; the project folder is only the working directory.
		cmd := exec.Command(b.self, append([]string{"--" + flagVM, vm.Name}, args...)...)
		cmd.Dir = vm.Workspace
		return cmd, nil
	default:
		return nil, fmt.Errorf("unknown action %q", action)
	}
}

// GitPushCommand returns the confirmed git push of the project of vm (see gitPushCommand).
func (b uiBackend) GitPushCommand(vm inventory.VM, push tui.GitPush) (*exec.Cmd, error) {
	if vm.Workspace == "" {
		return nil, fmt.Errorf("VM %s has no project folder", vm.Name)
	}
	return gitPushCommand(vm.Workspace, push)
}

// gitPushTimeout bounds determining the branch and upstream for a git push.
const gitPushTimeout = 10 * time.Second

// gitPushCommand returns the git push of the confirmed branch in the project folder dir:
// exactly the confirmed commit to the branch of the same name on its remote, setting the
// upstream if the branch has none (like 'git push' with push.default=simple). The refspec
// is explicit, so push.default=matching cannot send other branches. It fails if the
// checked out branch, its commit or its upstream changed since the confirmation, and
// leaves cases that a plain push would treat differently to the terminal: an upstream of
// another name (e.g. feature tracking origin/main) or a pushRemote/pushDefault other than
// the upstream's remote. The UI runs it on its terminal (tui.Overview.startGitPush), so
// ssh and git can ask for a key passphrase, a password or an unknown host key.
func gitPushCommand(dir string, push tui.GitPush) (*exec.Cmd, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitPushTimeout)
	defer cancel()

	repo := gitsync.Repo{Dir: dir}
	branch, err := repo.CurrentBranch(ctx)
	if err != nil {
		return nil, err
	}
	if branch != push.Branch {
		return nil, fmt.Errorf("the checked out branch changed from %s to %s; nothing pushed", push.Branch, branch)
	}
	source := "refs/heads/" + branch
	head, err := repo.ResolveCommit(ctx, source)
	if err != nil {
		return nil, err
	}
	if push.Head == "" || head != push.Head {
		return nil, fmt.Errorf("%s has new commits since the confirmation; nothing pushed, check and push again", branch)
	}
	status, err := repo.UpstreamStatus(ctx, branch)
	if err != nil {
		return nil, err
	}
	if status.Remote == "" {
		return nil, fmt.Errorf("%s has no upstream and the project has no %s remote", branch, gitsync.DefaultPushRemote)
	}
	if status.Remote != push.Remote || status.Upstream != push.Upstream {
		return nil, fmt.Errorf("the upstream of %s changed to %s; nothing pushed", branch, orNone(status.Upstream))
	}
	if status.MergeRef != "" && status.MergeRef != source {
		return nil, fmt.Errorf("%s tracks %s under another name; push it from a terminal", branch, status.Upstream)
	}
	pushRemote, err := repo.ConfiguredPushRemote(ctx, branch)
	if err != nil {
		return nil, err
	}
	if pushRemote != "" && pushRemote != status.Remote {
		return nil, fmt.Errorf("%s is pushed to %s (pushRemote/pushDefault), not to %s; push it from a terminal",
			branch, pushRemote, status.Remote)
	}

	args := []string{"push", status.Remote, head + ":" + source}
	if status.Upstream == "" {
		// --set-upstream needs the branch as source; its commit was checked just above.
		args = []string{"push", "--set-upstream", status.Remote, source + ":" + source}
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	return cmd, nil
}

// orNone returns s, or "none" if it is empty.
func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// BuildCommand implements tui.Backend.
func (b uiBackend) BuildCommand(vm inventory.VM, opts tui.BuildOptions) (*exec.Cmd, error) {
	if vm.Workspace == "" {
		return nil, fmt.Errorf("VM %s has no project folder", vm.Name)
	}
	args := []string{"build"}
	if opts.NoCache {
		args = append(args, "--"+flagNoCache)
	}
	if opts.Pull {
		args = append(args, "--"+flagPull)
	}
	cmd := exec.Command(b.self, append([]string{"--" + flagVM, vm.Name}, args...)...)
	cmd.Dir = vm.Workspace
	return cmd, nil
}

// StartCommand implements tui.Backend.
func (b uiBackend) StartCommand(vm inventory.VM, opts tui.StartOptions) (*exec.Cmd, error) {
	action := tui.ActionStart
	if opts.Restart {
		action = tui.ActionRestart
	}
	cmd, err := b.Command(action, &vm)
	if err != nil {
		return nil, err
	}
	if opts.GrowDataDisk > 0 {
		cmd.Args = append(cmd.Args, "--"+flagGrowDataDisk, strconv.FormatInt(opts.GrowDataDisk, 10))
	}
	if opts.KeepDataDisk {
		cmd.Args = append(cmd.Args, "--"+flagKeepDataDisk)
	}
	if opts.Rebuild {
		cmd.Args = append(cmd.Args, "--"+flagRebuild)
	}
	return cmd, nil
}

// MountCommand implements tui.Backend: kastl mount of source, which must be absolute or
// start with ~/ (the UI has no meaningful working directory to resolve it against).
func (b uiBackend) MountCommand(vm inventory.VM, source, name string) (*exec.Cmd, error) {
	if vm.Workspace == "" {
		return nil, fmt.Errorf("VM %s has no project folder", vm.Name)
	}
	abs, err := expandMountSource(source)
	if err != nil {
		return nil, err
	}
	args := []string{"--" + flagVM, vm.Name, "mount"}
	if name != "" {
		err = seed.ValidateRuntimeMountName(name)
		if err != nil {
			return nil, err
		}
		args = append(args, "--"+flagMountName+"="+name)
	}
	// abs starts with "/", so it cannot be taken for a flag.
	cmd := exec.Command(b.self, append(args, abs)...)
	cmd.Dir = vm.Workspace
	return cmd, nil
}

// UnmountCommand implements tui.Backend.
func (b uiBackend) UnmountCommand(vm inventory.VM, name string, force bool) (*exec.Cmd, error) {
	if vm.Workspace == "" {
		return nil, fmt.Errorf("VM %s has no project folder", vm.Name)
	}
	err := seed.ValidateRuntimeMountName(name)
	if err != nil {
		return nil, err
	}
	args := []string{"--" + flagVM, vm.Name, "unmount"}
	if force {
		args = append(args, "--"+flagForce)
	}
	cmd := exec.Command(b.self, append(args, name)...)
	cmd.Dir = vm.Workspace
	return cmd, nil
}

// expandMountSource turns a directory typed in the UI into an absolute path: "~" and "~/…"
// are relative to the home directory, other relative paths are refused.
func expandMountSource(source string) (string, error) {
	source = strings.TrimSpace(source)
	if source == "~" || strings.HasPrefix(source, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand %q: %w", source, err)
		}
		source = filepath.Join(home, strings.TrimPrefix(source, "~"))
	}
	if !filepath.IsAbs(source) {
		return "", fmt.Errorf("%q is not an absolute path: give /… or ~/…", source)
	}
	return filepath.Clean(source), nil
}

// Review implements tui.Backend.
func (uiBackend) Review(vm inventory.VM, branch string) (tui.ReviewPlan, error) {
	if vm.Workspace == "" {
		return tui.ReviewPlan{}, fmt.Errorf("VM %s has no project folder", vm.Name)
	}

	ctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
	defer cancel()

	repo := gitsync.Repo{Dir: vm.Workspace}
	current, err := repo.CurrentBranch(ctx)
	if err != nil {
		return tui.ReviewPlan{}, err
	}
	if branch == "" {
		branch = reviewBranch(ctx, repo, current)
	} else if branch != current && repo.HasLocalBranch(ctx, branch) {
		// Chosen before the fetch; the host may have created the branch meanwhile. Its VM
		// commits belong on it, not on the current branch.
		return tui.ReviewPlan{}, fmt.Errorf("the host has a branch %s now: git switch %s, then review",
			termsafe.Line(branch), termsafe.Line(branch))
	}
	if !repo.HasRemoteBranch(ctx, branch) {
		return tui.ReviewPlan{}, fmt.Errorf("%s not found in the VM", displayRef(branch))
	}

	// Pin the reviewed range: the merge must not pick up commits fetched after the review started.
	base, head, err := pinReview(ctx, repo, branch)
	if err != nil {
		return tui.ReviewPlan{}, err
	}

	src := review.Source{Dir: vm.Workspace, Base: base, Head: head, SensitivePaths: projectSensitivePaths(vm.Workspace)}
	merge := func(ctx context.Context) error {
		return repo.MergeFastForward(ctx, current, base, head)
	}
	title := fmt.Sprintf("%s · %s ← %s (%s)", vm.Name, termsafe.Line(current), displayRef(branch), shortHash(head))
	return tui.ReviewPlan{Source: src, Title: title, Branch: branch, Into: current, Merge: merge}, nil
}

// uiMaxOtherBranches bounds the VM branches the UI checks for commits only in the VM on
// every scan (the VM chooses their number), like the checks for unfetched commits.
const uiMaxOtherBranches = 8

// otherVMBranches returns the fetched VM branches other than current with commits only
// in the VM, and the number of VM branches not checked.
func otherVMBranches(ctx context.Context, repo gitsync.Repo, current string) ([]tui.BranchCommits, int, error) {
	return otherVMBranchesUpTo(ctx, repo, current, uiMaxOtherBranches)
}

// otherVMBranchesUpTo is otherVMBranches checking at most limit VM branches besides current.
func otherVMBranchesUpTo(ctx context.Context, repo gitsync.Repo, current string, limit int) ([]tui.BranchCommits, int, error) {
	// NewInVM checks current first; it is not counted against the limit of the others.
	found, unchecked, err := repo.NewInVM(ctx, current, limit+1)
	if err != nil {
		return nil, 0, err
	}
	var others []tui.BranchCommits
	for _, b := range found {
		if b.Branch == current {
			continue
		}
		other := tui.BranchCommits{Branch: b.Branch, Commits: len(b.Commits), OnHost: repo.HasLocalBranch(ctx, b.Branch)}
		if !other.OnHost {
			// Only then m may merge it into current, which must fast-forward.
			other.Diverged = !repo.FastForwards(ctx, b.Branch)
		}
		others = append(others, other)
	}
	return others, unchecked, nil
}

// reviewBranch returns the VM branch the review of the UI (m) merges into the current
// host branch, see tui.VMInfo.ReviewBranch: vm/<current> if it has commits to review,
// else a VM branch the host has no branch for (e.g. merged and deleted on the host while
// the VM kept working on it).
func reviewBranch(ctx context.Context, repo gitsync.Repo, current string) string {
	info := tui.VMInfo{Branch: current}
	if repo.HasRemoteBranch(ctx, current) {
		incoming, _, err := repo.Divergence(ctx, current)
		if err == nil {
			info.Incoming = incoming
		}
	}
	info.OtherBranches, _, _ = otherVMBranches(ctx, repo, current)
	return info.ReviewBranch()
}

// mountInfos describes the configured mounts of the project in workspace like 'kastl status':
// targets inside the repository as ~/<guest repository path>/<target>.
func mountInfos(mounts []config.Mount, workspace string) []tui.MountInfo {
	infos := make([]tui.MountInfo, 0, len(mounts))
	for _, m := range mounts {
		target := m.Target
		if m.InRepo() {
			target = "~/" + guestRepoTarget(gitsync.RepoName(workspace), m.Target)
		}
		infos = append(infos, tui.MountInfo{Source: m.Source, Target: target, ReadOnly: m.IsReadOnly()})
	}
	return infos
}

// branchNotInVM reports whether the host branch is missing in the VM, given the guest
// branch heads. fetched reports whether vm/<branch> exists: a push creates it at once,
// while the cached guest status may still lack the branch for a few seconds.
func branchNotInVM(branch string, heads map[string]string, fetched func() bool) bool {
	if branch == "" {
		return false // Detached HEAD or unknown.
	}
	_, inVM := heads[branch]
	return !inVM && !fetched()
}

// repoInfo adds the work left in the VM to info: uncommitted files, branches not fetched
// and whether the current host branch is missing in the VM.
// The agent reads and caches the guest status; comparing it with the fetched refs happens on
// every scan, so the reminder disappears right after a fetch.
func repoInfo(ctx context.Context, vm inventory.VM, repo gitsync.Repo, selected bool, info *tui.VMInfo) {
	maxAge := repoStatusMaxAgeOther
	if selected {
		maxAge = repoStatusMaxAgeSelected
	}
	status, err := agentclient.New(vm.Paths.VsockSocket()).RepoStatus(ctx, maxAge)
	if err != nil || !status.Available {
		return // No repository yet or unreadable: unknown.
	}

	info.Dirty = status.Dirty
	if status.DirtyUnknown && status.Dirty == 0 {
		info.Dirty = -1
	}
	info.NotInVM = branchNotInVM(info.Branch, status.Heads, func() bool {
		return repo.HasRemoteBranch(ctx, info.Branch)
	})
	unfetched, err := repo.BranchesWithUnfetchedCommits(ctx, status.Heads, info.Branch)
	if err == nil {
		info.Unfetched = unfetched
	}
	tagInfo(ctx, repo, status.Tags, info)
}

// tagInfo adds the host tags on the current branch that the VM lacks or has pointing
// elsewhere to info, given the guest tags. Left unknown (none) without a branch or with
// guestTags nil (too many tags).
func tagInfo(ctx context.Context, repo gitsync.Repo, guestTags map[string]string, info *tui.VMInfo) {
	if info.Branch == "" || guestTags == nil {
		return
	}
	hostTags, err := repo.TagsOn(ctx, info.Branch)
	if err != nil {
		return // Best effort, like the other facts.
	}
	info.TagsNotInVM, info.TagsDiffer = gitsync.CompareTags(hostTags, guestTags)
}

// savedRepoInfo adds the work left in a stopped VM to info, from the repository status the
// daemon saved when the VM stopped (a stopped VM cannot change it). Unknown without one.
func savedRepoInfo(ctx context.Context, vm inventory.VM, repo gitsync.Repo, info *tui.VMInfo) {
	var status agentclient.RepoStatus
	err := state.ReadJSON(vm.Paths.RepoStatusFile(), &status)
	if err != nil || status.Validate() != nil || !status.Available {
		return // None saved (crash, guest powered off by itself) or broken.
	}
	info.Dirty = status.Dirty
	if status.DirtyUnknown && status.Dirty == 0 {
		info.Dirty = -1
	}
	unfetched, err := repo.BranchesWithUnfetchedCommits(ctx, status.Heads, info.Branch)
	if err == nil {
		info.Unfetched = unfetched
	}
	tagInfo(ctx, repo, status.Tags, info)
}

// isDir reports whether path is an accessible directory.
func isDir(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
