package tui

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/review"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

const (
	// refreshInterval is the automatic rescan interval of the overview.
	refreshInterval = 3 * time.Second
	// scanTimeout bounds the inventory part of a scan (the VM infos have infoTimeout each).
	scanTimeout = 20 * time.Second
	// infoTimeout bounds collecting the infos of one VM during a scan.
	infoTimeout = 2 * time.Second
	// statusTTL is how long a status message stays in the header.
	statusTTL = 5 * time.Second
	// pendingReviewTTL is how long a review loaded in the background waits to be opened
	// with m; after that it is loaded again (and fetched first if the VM runs).
	pendingReviewTTL = 2 * time.Minute
)

// VM actions offered by the overview.
const (
	ActionStart   = "start"
	ActionStop    = "stop"
	ActionRestart = "restart"
	ActionDestroy = "destroy"
	// ActionRecreate destroys the VM and starts a fresh one.
	ActionRecreate = "recreate"
	ActionBuild    = "build"
	ActionFetch    = "fetch"
	ActionPush     = "push"
	// ActionPushSwitch pushes the current host branch and checks it out in the VM
	// (kastl push --switch), offered after merging another VM branch into it.
	ActionPushSwitch = "push --switch"
	ActionZed        = "zed"
	ActionShell      = "shell"
	ActionConfig     = "config"
	ActionPrune      = "prune"
	ActionDryRun     = "prune-preview"

	// ActionGitPush pushes the current host branch to its upstream (e.g. origin) with git.
	ActionGitPush = "git-push"
	// ActionMount mounts a host directory read-only into the running VM until it stops
	// (kastl mount), ActionUnmount removes such a mount.
	ActionMount   = "mount"
	ActionUnmount = "unmount"
)

// Overview-only UI actions.
const (
	actRefresh = "refresh"
	actLogs    = "logs"
	actReview  = "review"
	actPrune   = "prune-dialog"
	// actStartStop starts a stopped VM and stops a running one.
	actStartStop = "start-stop"
	// actRecreate toggles "start fresh afterwards" in the destroy dialog.
	actRecreate = "destroy-recreate"
	// actNoCache and actPull toggle the build options in the build dialog.
	actNoCache = "build-no-cache"
	actPull    = "build-pull"
	// actCancelJob asks to cancel the running job of the selected VM.
	actCancelJob = "cancel-job"
	// actMouse releases the mouse to the terminal (text selection) and takes it back.
	actMouse = "mouse"
	// actCopy copies the content of panel [3] to the clipboard (OSC 52).
	actCopy = "copy-output"
	// actKeepSize starts from the data disk dialog without growing the disk (actConfirm
	// grows it).
	actKeepSize = "keep-data-disk"
	// actRebuild toggles the rebuild option of the restart dialog.
	actRebuild = "restart-rebuild"
	// actMountField switches the field of the mount dialog, actForceUnmount toggles
	// detaching a mount the VM reports in use in the unmount dialog.
	actMountField   = "mount-field"
	actForceUnmount = "unmount-force"
)

// Backend connects the overview with the kastl commands.
type Backend interface {
	// Scan returns all VMs, images and caches.
	Scan(ctx context.Context) (*inventory.Inventory, error)
	// Info returns facts about a VM beyond the inventory. It is best effort: facts that
	// cannot be determined keep their unknown values. selected is true for the VM selected
	// in the list, whose facts should be fresher.
	Info(ctx context.Context, vm inventory.VM, selected bool) VMInfo
	// Command returns the command for an action. vm is nil for prune actions.
	Command(action string, vm *inventory.VM) (*exec.Cmd, error)
	// GitPushCommand returns the git push of the project of a VM, exactly as confirmed:
	// it fails if the checked out branch or its upstream changed since.
	GitPushCommand(vm inventory.VM, push GitPush) (*exec.Cmd, error)
	// BuildCommand returns the command that builds the root disk of a VM.
	BuildCommand(vm inventory.VM, opts BuildOptions) (*exec.Cmd, error)
	// StartCommand returns the command that starts or restarts a VM.
	StartCommand(vm inventory.VM, opts StartOptions) (*exec.Cmd, error)
	// MountCommand returns the command that mounts the host directory source (as typed:
	// absolute or ~/…) read-only into the running VM as name ("" for the default).
	MountCommand(vm inventory.VM, source, name string) (*exec.Cmd, error)
	// UnmountCommand returns the command that removes the mount name of 'kastl mount',
	// detaching it although the VM reports it in use if force is set.
	UnmountCommand(vm inventory.VM, name string, force bool) (*exec.Cmd, error)
	// Review returns the review source for the VM's project (after a fetch) of the VM branch
	// branch, or of VMInfo.ReviewBranch if branch is "", and a function that fast-forwards
	// the current host branch to the reviewed commits.
	Review(vm inventory.VM, branch string) (ReviewPlan, error)
}

// ReviewPlan is a merge review prepared by Backend.Review.
type ReviewPlan struct {
	// Source reads the commits and files to review, Title heads the review.
	Source review.Source
	Title  string
	// Branch is the VM branch under review (untrusted), Into the host branch it is merged
	// into. They differ when the VM works on a branch the host does not have.
	Branch, Into string
	// Merge fast-forwards Into to the reviewed commits.
	Merge func(context.Context) error
}

// VMInfo holds facts about a VM beyond the inventory, shown in the list and the details.
type VMInfo struct {
	// Branch is the checked out branch of the project, "" if unknown.
	Branch string
	// Head is the commit Branch points to, "" if unknown.
	Head string
	// Incoming counts the fetched VM commits not merged into HEAD (to review), Outgoing
	// the host commits not in the VM (to push). Both are -1 if unknown.
	Incoming, Outgoing int
	// OtherBranches are the fetched VM branches other than Branch with commits only in the
	// VM (not on the host branch of the same name, or on no host branch if there is none),
	// sorted by name. The VM may work on another branch than the host has checked out,
	// e.g. one the host merged and deleted. OtherBranchesUnchecked counts the VM branches
	// not checked (the VM chooses their number).
	OtherBranches          []BranchCommits
	OtherBranchesUnchecked int
	// Unfetched are the VM branches with commits that were not fetched yet (guest names,
	// untrusted text).
	Unfetched []string
	// NotInVM reports that Branch exists neither in the VM repository nor as fetched
	// vm/<branch>, so its commits need a push. Only known while the VM runs.
	NotInVM bool
	// TagsNotInVM are the host tags on Branch that the VM lacks (sorted; push sends them),
	// TagsDiffer those the VM has pointing elsewhere (push keeps the VM's). nil if none or
	// unknown.
	TagsNotInVM, TagsDiffer []string
	// Upstream is the upstream of Branch on the host, e.g. origin/main; "" if it has none.
	Upstream string
	// PushRemote is the remote 'git push' sends Branch to: the remote of Upstream, or
	// origin for a branch without upstream. "" if there is none.
	PushRemote string
	// Unpushed counts the commits of Branch not pushed to PushRemote, Behind the commits
	// of Upstream missing in Branch, as of the last fetch from the remote. -1 if unknown.
	Unpushed, Behind int
	// Backups counts the saved VM states of the project (refs/kastl-backup/), BackupsUnique
	// those with commits that are on no branch ('kastl backups').
	Backups, BackupsUnique int
	// Dirty counts the uncommitted files in the VM repository, -1 if unknown.
	Dirty int
	// HostDirty counts the uncommitted files in the project folder on the host, -1 if
	// unknown. Neither push (p) nor git push (P) carries them.
	HostDirty int
	// SSHPort is the local SSH port, 0 if unknown.
	SSHPort int
	// Forwards are the forwarded host ports: those a running VM listens on, otherwise the
	// configured ones.
	Forwards []int
	// Mounts are the configured mounts (paths from the untrusted repository config),
	// followed by those of 'kastl mount' while the VM runs (MountInfo.Runtime).
	Mounts []MountInfo
	// NewCommits summarize the newest fetched VM commits to review ("<hash> <subject>",
	// untrusted), at most MaxNewCommits; Incoming tells how many there are in total.
	NewCommits []string
	// Since is the start time of a running VM, zero if unknown.
	Since time.Time
	// GPUs describe the GPUs passed through to the running VM, otherwise the assigned ones
	// (address and model, see inventory.Resources.GPUs).
	GPUs []string
	// Warnings are non-fatal setup problems reported by the guest (untrusted text).
	Warnings []string
}

// GitPush is a confirmed git push: the branch and where it goes, as shown in the dialog.
type GitPush struct {
	// Branch is the host branch to push.
	Branch string
	// Remote is the remote it is pushed to, Upstream its upstream ("" if it has none yet:
	// the push sets it).
	Remote, Upstream string
	// Head is the commit of Branch the dialog counted the unpushed commits for; exactly
	// this commit is pushed.
	Head string
}

// BranchCommits counts the commits of a fetched VM branch that are only in the VM.
type BranchCommits struct {
	// Branch is the VM branch name (untrusted).
	Branch string
	// Commits counts its commits only in the VM.
	Commits int
	// OnHost tells whether the host has a branch of the same name: its commits are merged
	// there (git switch, then m), not into the current branch.
	OnHost bool
	// Diverged tells that it does not contain the host's HEAD: the current branch cannot
	// be fast-forwarded to it before the VM rebases it onto host/<Branch>.
	Diverged bool
}

// ReviewBranch returns the VM branch that m reviews and merges into Branch: vm/<Branch>
// if it has commits to review, otherwise the first other VM branch without a host branch
// of its name (the host merged and deleted the branch the VM works on) that Branch can be
// fast-forwarded to, otherwise Branch. A VM branch the host has is never merged into
// another host branch; a diverged one would only fail after the review.
func (i VMInfo) ReviewBranch() string {
	if i.Incoming > 0 {
		return i.Branch
	}
	for _, b := range i.OtherBranches {
		if !b.OnHost && !b.Diverged {
			return b.Branch
		}
	}
	return i.Branch
}

// MergeCandidates returns the VM branches m can review and fast-forward Branch to: Branch
// itself if vm/<Branch> has commits to review, then every other VM branch without a host
// branch of its name that does not diverge, in the order of OtherBranches. With two or
// more, m asks which one.
func (i VMInfo) MergeCandidates() []string {
	var candidates []string
	if i.Incoming > 0 {
		candidates = append(candidates, i.Branch)
	}
	for _, b := range i.OtherBranches {
		if !b.OnHost && !b.Diverged {
			candidates = append(candidates, b.Branch)
		}
	}
	return candidates
}

// MaxNewCommits is the number of VM commits to review listed in the details.
const MaxNewCommits = 5

// MountInfo describes a mount of a VM for the details.
type MountInfo struct {
	// Source is the host folder relative to the project, Target the guest path
	// (~/… inside the guest repository). Both are untrusted.
	Source, Target string
	ReadOnly       bool
	// Runtime marks a mount of 'kastl mount' (read-only, until the VM stops): Source is
	// the absolute host directory, Name its name in /mnt/host.
	Runtime bool
	Name    string
}

// BuildOptions are the options of the build action.
type BuildOptions struct {
	// NoCache builds without the layer cache.
	NoCache bool
	// Pull pulls the base image before building.
	Pull bool
}

// StartOptions are the options of the start and restart actions.
type StartOptions struct {
	// Restart stops the running VM first.
	Restart bool
	// GrowDataDisk confirms growing the data disk to vm.dataDisk of the repository config,
	// which must still be this size (bytes). KeepDataDisk declines it; with neither, the
	// start only notes that the disk could grow.
	GrowDataDisk int64
	KeepDataDisk bool
	// Rebuild rebuilds the root disk from the Containerfile first (kastl restart --rebuild).
	Rebuild bool
}

// UnknownVMInfo returns a VMInfo with all facts unknown.
func UnknownVMInfo() VMInfo {
	return VMInfo{Incoming: -1, Outgoing: -1, Dirty: -1, HostDirty: -1, Unpushed: -1, Behind: -1}
}

// needsGitPush reports whether Branch has commits that are not pushed to PushRemote.
func (i VMInfo) needsGitPush() bool {
	return i.PushRemote != "" && i.Unpushed > 0
}

// Panels of the overview. They share the pane type (and focus actions) with the review.
const (
	paneVMs     = paneCommits
	paneDetails = paneFiles
	paneOutput  = paneDiff
)

// outputMode selects what the output panel shows.
type outputMode int

const (
	outputJob outputMode = iota
	outputDaemonLog
	outputConsoleLog
	// outputPrevDaemonLog and outputPrevConsoleLog show the logs of the boot before the
	// current or last one (kastl start keeps them as *.prev).
	outputPrevDaemonLog
	outputPrevConsoleLog
	// outputModes is the number of output modes.
	outputModes
)

// Messages of the overview.
type (
	// scanMsg carries the inventory of a scan; the infos of its VMs follow as infoMsg.
	scanMsg struct {
		inv *inventory.Inventory
		err error
	}
	// infoMsg carries the info of one VM of the running scan.
	infoMsg struct {
		name string
		info VMInfo
	}
	tickMsg    struct{}
	jobLineMsg struct {
		key  string
		line string
	}
	jobDoneMsg struct {
		key string
		err error
	}
	execDoneMsg struct {
		action string
		err    error
	}
	// reviewReadyMsg carries a merge review prepared in the background.
	reviewReadyMsg struct {
		name string
		// workspace is the project folder of the VM when the review was requested: VM
		// names are reused after a destroy, possibly by another project.
		workspace string
		note      string
		review    *MergeReview
		merge     func(context.Context) error
		// branch is the VM branch under review, into the host branch it is merged into.
		branch, into string
		err          error
		// keys is keyPresses when the review was requested.
		keys int
		// readyAt is when the review was set aside as pending (see showReview).
		readyAt time.Time
	}
	// gitPushReadyMsg carries the command of a confirmed git push, prepared in the background.
	gitPushReadyMsg struct {
		key string
		cmd *exec.Cmd
		err error
	}
	// gitPushDoneMsg reports the end of a git push run on the terminal (see startGitPush).
	gitPushDoneMsg struct {
		key, name, title string
		// output is what the push printed, as lines (untrusted: remote messages).
		output []string
		err    error
	}
	mergeDoneMsg struct {
		key string
		// branch is the merged VM branch, into the host branch (see ReviewPlan).
		branch, into string
		err          error
	}
	// killJobMsg escalates the cancellation of job, if it still runs under key.
	killJobMsg struct {
		key string
		job *job
	}
)

// stopPrompt is the open confirmation to stop a VM: a stop ends every shell and process
// in it.
type stopPrompt struct {
	vm string
}

// followPrompt is the open question after merging the VM branch branch (untrusted) into
// another host branch into: push into and switch the VM to it, so its next commits do not
// land on a branch the host does not have again.
type followPrompt struct {
	vm           string
	branch, into string
}

// pickPrompt asks which VM branch m reviews and merges into the current host branch, if
// more than one could be (VMInfo.MergeCandidates).
type pickPrompt struct {
	vm string
	// branches are the candidates (VM branch names, untrusted), cursor the selected one.
	branches []string
	cursor   int
}

// cancelPrompt is the open confirmation to cancel the running job of a VM.
type cancelPrompt struct {
	key string
	job *job
}

// destroyPrompt is the open destroy confirmation: the VM name must be typed.
type destroyPrompt struct {
	vm    string
	typed string
	// recreate starts a fresh VM after the destroy.
	recreate bool
	// withoutProject is set if the project of the VM is gone or unknown: its commits
	// cannot be backed up and there is nothing to start a fresh VM for.
	withoutProject bool
}

// gitPushPrompt is the open git push confirmation, with the state it was opened for.
type gitPushPrompt struct {
	vm   string
	info VMInfo
}

// growPrompt is the open question whether a start or restart grows the data disk to
// vm.dataDisk of the repository config (Resources.DataDiskGrowTo).
type growPrompt struct {
	vm, action string
	from, to   int64
	// rebuild carries the choice of the restart dialog.
	rebuild bool
}

// restartPrompt is the open restart dialog: a restart ends every shell and process in the
// VM; rebuild rebuilds the root disk before the restart.
type restartPrompt struct {
	vm      string
	rebuild bool
}

// buildPrompt is the open build dialog with its options.
type buildPrompt struct {
	vm   string
	opts BuildOptions
}

// Overview is the `kastl ui` view: all VMs, their details and an output/log panel,
// with lazygit-like keys and mouse support. It can open the merge review.
type Overview struct {
	backend Backend
	pal     palette
	now     func() time.Time

	inv     *inventory.Inventory
	infos   map[string]VMInfo
	scanErr error
	// scanning is true while a scan runs, from the inventory until the last VM info;
	// at most one scan runs at a time, so results cannot arrive out of order. rescan
	// requests another scan after the current one. pendingInfos counts the VM infos the
	// running scan still waits for.
	scanning     bool
	rescan       bool
	pendingInfos int
	// cpu is the CPU usage per VM name between the last two scans (-1 unknown).
	cpu     map[string]float64
	prevRes map[string]inventory.Resources
	vm      int
	// vmOff is the first visible VM; kept in sync by Update for rendering and clicks.
	vmOff int

	focus pane
	mode  outputMode
	// outputs holds the job output per VM name, and of host jobs under hostKey.
	outputs map[string]*output
	// showHost shows the host output instead of the selected VM's until the selection changes.
	showHost bool
	logLines []string
	logOff   int
	// logBack is how many lines the log view is scrolled up from the end; 0 follows new
	// lines. Kept across the periodic reloads (reloadLog), reset when another log is shown.
	logBack int

	// jobs are the running background jobs by key: at most one per VM and one for the host.
	jobs map[string]*job

	review *MergeReview

	width, height int
	help          bool
	confirmPrune  bool
	// confirmQuit is the open confirmation to cancel the running jobs and quit; quitting
	// is set once they are being cancelled, the UI quits when the last one ended.
	confirmQuit bool
	// merging holds the VMs whose reviewed commits are being merged (no job, but quitting
	// or another action of the VM must wait for it).
	merging map[string]bool
	// keyPresses counts the keys pressed, so a review that finished loading can tell
	// whether the user did something else meanwhile; pendingReview is such a review,
	// opened by the next m on its VM (same project, within pendingReviewTTL).
	keyPresses    int
	pendingReview *reviewReadyMsg
	// quitting is set while the jobs cancelled for quitting end; a job started meanwhile
	// resets it (the user went on working).
	quitting bool
	// forceQuitArmedAt is when a quit request found only merges running: another one
	// within statusTTL quits anyway (a hanging post-merge hook or LFS download must not
	// trap the user; a habitual q minutes later must not cut a merge off).
	forceQuitArmedAt time.Time
	destroy          *destroyPrompt
	build            *buildPrompt
	grow             *growPrompt
	gitPush          *gitPushPrompt
	cancel           *cancelPrompt
	stop             *stopPrompt
	restart          *restartPrompt
	pick             *pickPrompt
	follow           *followPrompt
	mount            *mountPrompt
	unmount          *unmountPrompt
	// exec suspends the UI and runs a command on its terminal (tea.Exec; replaced in tests).
	exec     func(tea.ExecCommand, tea.ExecCallback) tea.Cmd
	status   string
	statusAt time.Time
	// mouseReleased leaves the mouse to the terminal, so text can be selected without
	// Shift (which some terminals, e.g. COSMIC Terminal, do not support).
	mouseReleased bool
	// version is the version of kastl, shown next to the title.
	version string
	// withoutZed hides the Zed action (see Options.WithoutZed).
	withoutZed bool
	// initialName and initialWorkspace pick the VM selected after the first scan that finds
	// VMs (see Options.SelectVM); initialSelected is set once that scan was applied.
	initialName, initialWorkspace string
	initialSelected               bool
}

// Options configures the overview.
type Options struct {
	// Version is the version of kastl, shown in the header.
	Version string
	// WithoutZed hides the Zed action: in an SSH session without a display, Zed would open
	// on the host running the UI instead of the computer the user sits at.
	WithoutZed bool
	// SelectVM names the VM to select initially (kastl --vm <id> ui), if it exists.
	SelectVM string
	// SelectWorkspace is the canonical project folder whose VM to select initially if
	// SelectVM is empty or not found ('kastl ui' run inside a project).
	SelectWorkspace string
}

// NewOverview creates the overview.
func NewOverview(backend Backend, opts Options) *Overview {
	return &Overview{
		backend: backend, version: opts.Version, withoutZed: opts.WithoutZed,
		initialName: opts.SelectVM, initialWorkspace: opts.SelectWorkspace,
		pal: defaultPalette(), now: time.Now, focus: paneVMs,
		infos: make(map[string]VMInfo), cpu: make(map[string]float64), prevRes: make(map[string]inventory.Resources),
		outputs: make(map[string]*output), jobs: make(map[string]*job), merging: make(map[string]bool),
		exec: tea.Exec,
	}
}

// RunOverview shows the overview until the user quits.
func RunOverview(backend Backend, opts Options) error {
	_, err := tea.NewProgram(NewOverview(backend, opts)).Run()
	if err != nil {
		return fmt.Errorf("run ui: %w", err)
	}
	return nil
}

// Init implements tea.Model.
func (o *Overview) Init() tea.Cmd {
	return tea.Batch(o.scan(), tick())
}

// tick schedules the next automatic refresh.
func tick() tea.Cmd {
	return tea.Tick(refreshInterval, func(time.Time) tea.Msg { return tickMsg{} })
}

// scan rescans the inventory and the VM infos in the background. If a scan is already
// running, another one is queued, so changes made by an action are always picked up.
func (o *Overview) scan() tea.Cmd {
	if o.scanning {
		o.rescan = true
		return nil
	}
	o.scanning = true

	backend := o.backend
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
		defer cancel()
		inv, err := backend.Scan(ctx)
		return scanMsg{inv: inv, err: err}
	}
}

// scanInfos collects the infos of all VMs of the inventory just applied, in parallel and
// each as its own message: the list shows at once, and a slow VM (e.g. a guest that does
// not answer) delays only its own details. Until its info arrives, a VM keeps the one of
// the last scan.
func (o *Overview) scanInfos() tea.Cmd {
	var selected string
	if vm, ok := o.selected(); ok {
		selected = vm.Name
	}
	backend := o.backend
	cmds := make([]tea.Cmd, 0, len(o.inv.VMs))
	for _, vm := range o.inv.VMs {
		cmds = append(cmds, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), infoTimeout)
			defer cancel()
			return infoMsg{name: vm.Name, info: backend.Info(ctx, vm, vm.Name == selected)}
		})
	}
	o.pendingInfos = len(cmds)
	return tea.Batch(cmds...)
}

// scanDone ends the running scan and starts the queued one, if any.
func (o *Overview) scanDone() tea.Cmd {
	o.scanning = false
	if o.rescan {
		o.rescan = false
		return o.scan()
	}
	return nil
}

// scanIfIdle starts a scan unless one is running (used by the periodic refresh).
func (o *Overview) scanIfIdle() tea.Cmd {
	if o.scanning {
		return nil
	}
	return o.scan()
}

// Update implements tea.Model.
func (o *Overview) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := o.update(msg)
	o.syncOffsets()
	return o, cmd
}

// syncOffsets scrolls the VM list so that the selected VM is visible.
func (o *Overview) syncOffsets() {
	n := 0
	if o.inv != nil {
		n = len(o.inv.VMs)
	}
	o.vmOff = listWindow(o.vm, o.vmOff, n, o.layout().vms.h-2)
}

// update handles a message and returns the follow-up command.
func (o *Overview) update(msg tea.Msg) tea.Cmd {
	if o.review != nil {
		switch msg.(type) {
		case tea.KeyPressMsg, tea.MouseClickMsg, tea.MouseWheelMsg, tea.WindowSizeMsg, diffLoadedMsg, filesLoadedMsg:
			if size, ok := msg.(tea.WindowSizeMsg); ok {
				o.width, o.height = size.Width, size.Height
			}
			_, cmd := o.review.Update(msg)
			return cmd
		}
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		o.width, o.height = msg.Width, msg.Height
	case tickMsg:
		if o.status != "" && o.now().Sub(o.statusAt) >= statusTTL {
			o.status = ""
		}
		return tea.Batch(o.scanIfIdle(), tick())
	case scanMsg:
		o.scanErr = msg.err
		var infos tea.Cmd
		if msg.inv != nil {
			// The selection follows the VM, not its row: VMs added or removed above it
			// (sorted by name) would otherwise make the next key act on another VM.
			prev, hadPrev := o.selected()
			o.keepInfos(msg.inv)
			o.inv = msg.inv
			o.vm = min(o.vm, max(len(o.inv.VMs)-1, 0))
			if hadPrev {
				i := slices.IndexFunc(o.inv.VMs, func(vm inventory.VM) bool { return vm.Name == prev.Name })
				if i >= 0 {
					o.vm = i
				}
			}
			if !o.initialSelected && len(o.inv.VMs) > 0 {
				o.initialSelected = true
				i := initialVM(o.inv.VMs, o.initialName, o.initialWorkspace)
				if i >= 0 {
					o.vm = i
				}
			}
			o.updateCPU()
			if p := o.pendingReview; p != nil {
				vm, ok := o.vmByName(p.name)
				if !ok || vm.Workspace != p.workspace {
					o.pendingReview = nil // Destroyed, or the name now belongs to another project.
				}
			}
			// After the selection: the selected VM's details are read fresher.
			infos = o.scanInfos()
		}
		if o.mode != outputJob {
			o.reloadLog()
		}
		if o.pendingInfos == 0 {
			return o.scanDone() // Failed scan or no VMs.
		}
		return infos
	case infoMsg:
		if !o.scanning || o.pendingInfos == 0 {
			return nil // Not of a running scan (cannot happen: one scan at a time).
		}
		if _, ok := o.vmByName(msg.name); ok {
			o.infos[msg.name] = msg.info
		}
		o.pendingInfos--
		if o.pendingInfos == 0 {
			return o.scanDone()
		}
	case jobLineMsg:
		o.appendOutput(msg.key, termsafe.Line(msg.line))
		return o.waitJob(msg.key)
	case jobDoneMsg:
		cmd := o.finishJob(msg.key, msg.err)
		if o.quitDone() {
			return tea.Quit // The last cancelled job ended, see quit.
		}
		return cmd
	case killJobMsg:
		o.killJob(msg.key, msg.job)
	case execDoneMsg:
		switch {
		case msg.action == ActionConfig && msg.err != nil:
			// The editor's terminal output is gone once the UI resumes; the details show why.
			o.setStatus("local override is invalid – see [2], c to fix")
		case msg.action == ActionConfig:
			o.setStatus("local override saved – applies on the next start or restart (R)")
		case msg.err != nil:
			o.setStatus(fmt.Sprintf("%s failed: %v", msg.action, msg.err))
		}
		return o.scan()
	case reviewReadyMsg:
		o.showReview(msg)
	case gitPushReadyMsg:
		return o.startGitPush(msg)
	case gitPushDoneMsg:
		return o.finishGitPush(msg)
	case mergeDoneMsg:
		delete(o.merging, msg.key)
		if len(o.merging) == 0 {
			o.forceQuitArmedAt = time.Time{}
		}
		if msg.err != nil {
			o.setStatus("merge failed: " + termsafe.Line(msg.err.Error()))
		} else {
			o.setStatus("merged – push from the host as usual (git push)")
		}
		o.appendOutput(msg.key, o.status)
		if o.quitDone() {
			return tea.Quit
		}
		if msg.err == nil {
			o.askFollow(msg)
		}
		return o.scan()
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			return o.click(msg.X, msg.Y)
		}
	case tea.MouseWheelMsg:
		switch msg.Button {
		case tea.MouseWheelUp:
			o.wheel(msg.X, msg.Y, -1)
		case tea.MouseWheelDown:
			o.wheel(msg.X, msg.Y, 1)
		}
	case tea.KeyPressMsg:
		o.keyPresses++
		if o.mount != nil {
			return o.mountKey(msg) // A text field: needs the typed text, not the key name.
		}
		return o.handleKey(msg.String())
	case tea.PasteMsg:
		o.typeMount(msg.Content) // Only the mount dialog takes text.
	}
	return nil
}

// setStatus shows a message in the header for statusTTL.
func (o *Overview) setStatus(status string) {
	o.status, o.statusAt = status, o.now()
}

// overviewKeys maps keys to actions.
func overviewKeys() map[string]string {
	return map[string]string{
		"q": actQuit, "ctrl+c": actQuit, "?": actHelp,
		"1": actFocus1, "2": actFocus2, "3": actFocus3,
		"tab": actNextFocus, "shift+tab": actPrevFocus, "right": actNextFocus, "left": actPrevFocus,
		"S": actStartStop, "T": ActionStart, "R": ActionRestart, "D": ActionDestroy, "b": ActionBuild,
		"s": ActionShell, "z": ActionZed, "p": ActionPush, "P": ActionGitPush, "f": ActionFetch, "c": ActionConfig,
		"m": actReview, "enter": actReview,
		"M": ActionMount, "U": ActionUnmount,
		"x": actPrune, "r": actRefresh, "l": actLogs, "a": actCancelJob, "!": actMouse, "y": actCopy,
	}
}

// handleKey maps a key to an action.
func (o *Overview) handleKey(key string) tea.Cmd {
	if o.destroy != nil {
		return o.destroyKey(key)
	}
	if o.build != nil {
		return o.buildKey(key)
	}
	if o.grow != nil {
		return o.growKey(key)
	}
	if o.restart != nil {
		return o.restartKey(key)
	}
	if o.pick != nil {
		return o.pickKey(key)
	}
	if o.unmount != nil {
		return o.unmountKey(key)
	}
	if o.gitPush != nil || o.cancel != nil || o.stop != nil || o.follow != nil || o.confirmQuit {
		return o.confirmKey(key)
	}
	if o.confirmPrune {
		if key == "y" || key == "Y" { // Not enter: it also opens a review, prune deletes data disks.
			return o.do(actConfirm)
		}
		return o.do(actCancel)
	}
	if o.help {
		o.help = false
		return nil
	}
	switch key {
	case "down", "j":
		o.move(1)
		return nil
	case "up", "k":
		o.move(-1)
		return nil
	case "pgdown":
		o.scrollOutput(o.outputHeight() / 2)
		return nil
	case "pgup":
		o.scrollOutput(-o.outputHeight() / 2)
		return nil
	}
	if action, ok := overviewKeys()[key]; ok {
		return o.do(action)
	}
	return nil
}

// do executes an action.
func (o *Overview) do(action string) tea.Cmd {
	o.status = ""
	switch action {
	case actQuit:
		return o.quit()
	case actHelp:
		o.help = true
	case actFocus1:
		o.focus = paneVMs
	case actFocus2:
		o.focus = paneDetails
	case actFocus3:
		o.focus = paneOutput
	case actNextFocus:
		o.focus = min(o.focus+1, paneOutput)
	case actPrevFocus:
		o.focus = max(o.focus-1, paneVMs)
	case actRefresh:
		return o.scan()
	case actLogs:
		o.mode = (o.mode + 1) % outputModes
		o.loadLog()
	case actStartStop:
		return o.do(o.startOrStop())
	case ActionStart:
		if o.askGrowDataDisk(action) {
			return nil
		}
		return o.runVMJob(action, nil)
	case ActionRestart:
		o.askRestart()
	case actRebuild:
		if o.restart != nil {
			o.restart.rebuild = !o.restart.rebuild
		}
	case ActionStop:
		o.askStop()
	case ActionFetch, ActionPush, ActionZed:
		return o.runVMJob(action, nil)
	case ActionShell, ActionConfig:
		return o.runInteractive(action)
	case ActionDestroy:
		o.askDestroy()
	case ActionBuild:
		o.askBuild()
	case ActionGitPush:
		o.askGitPush()
	case ActionMount:
		o.askMount()
	case ActionUnmount:
		o.askUnmount()
	case actMountField:
		if o.mount != nil {
			o.mount.field = 1 - o.mount.field
		}
	case actForceUnmount:
		if o.unmount != nil {
			o.unmount.force = !o.unmount.force
		}
	case actRecreate:
		if o.destroy != nil && !o.destroy.withoutProject {
			o.destroy.recreate = !o.destroy.recreate
		}
	case actNoCache:
		if o.build != nil {
			o.build.opts.NoCache = !o.build.opts.NoCache
		}
	case actPull:
		if o.build != nil {
			o.build.opts.Pull = !o.build.opts.Pull
		}
	case actKeepSize:
		if o.grow != nil {
			return o.confirmGrow(false)
		}
	case actReview:
		return o.startReview()
	case actCancelJob:
		o.askCancelJob()
	case actMouse:
		o.mouseReleased = !o.mouseReleased
		if o.mouseReleased {
			o.setStatus("mouse released: select text with the mouse, ! takes it back")
		} else {
			o.setStatus("mouse active again")
		}
	case actCopy:
		return o.copyOutput()
	case actPrune:
		return o.startJob(hostKey, ActionDryRun, nil, func() tea.Cmd {
			o.confirmPrune = true
			return nil
		})
	case actConfirm:
		if o.destroy != nil {
			return o.confirmDestroy()
		}
		if o.build != nil {
			return o.confirmBuild()
		}
		if o.grow != nil {
			return o.confirmGrow(true)
		}
		if o.restart != nil {
			return o.confirmRestart()
		}
		if o.pick != nil {
			return o.confirmPick()
		}
		if o.mount != nil {
			return o.confirmMount()
		}
		if o.unmount != nil {
			return o.confirmUnmount()
		}
		if o.gitPush != nil {
			return o.confirmGitPush()
		}
		if o.confirmQuit {
			return o.confirmQuitJobs()
		}
		if o.cancel != nil {
			return o.confirmCancelJob()
		}
		if o.stop != nil {
			return o.confirmStop()
		}
		if o.follow != nil {
			return o.confirmFollow()
		}
		o.confirmPrune = false
		return o.startJob(hostKey, ActionPrune, nil, nil)
	case actCancel:
		if o.destroy != nil {
			o.destroy = nil
			o.setStatus("destroy cancelled")
			return nil
		}
		if o.build != nil {
			o.build = nil
			o.setStatus("build cancelled")
			return nil
		}
		if o.grow != nil {
			o.setStatus(o.grow.action + " cancelled")
			o.grow = nil
			return nil
		}
		if o.restart != nil {
			o.restart = nil
			o.setStatus("restart cancelled")
			return nil
		}
		if o.pick != nil {
			o.pick = nil
			o.setStatus("review cancelled")
			return nil
		}
		if o.mount != nil {
			o.mount = nil
			o.setStatus("mount cancelled")
			return nil
		}
		if o.unmount != nil {
			o.unmount = nil
			o.setStatus("unmount cancelled")
			return nil
		}
		if o.gitPush != nil {
			o.gitPush = nil
			o.setStatus("git push cancelled")
			return nil
		}
		if o.confirmQuit {
			o.confirmQuit = false
			o.setStatus("still running")
			return nil
		}
		if o.cancel != nil {
			o.cancel = nil
			o.setStatus("still running")
			return nil
		}
		if o.stop != nil {
			o.stop = nil
			o.setStatus("stop cancelled")
			return nil
		}
		if o.follow != nil {
			o.setStatus(followHint(o.follow.into))
			o.follow = nil
			return nil
		}
		o.confirmPrune = false
		o.setStatus("prune cancelled")
	}
	return nil
}

// hasProject reports whether the VM belongs to a reachable project. VMs in state unknown
// (project on an unmounted drive, broken config, no binding) cannot be loaded through
// their project: only destroying them by ID works, without a backup of their commits.
func hasProject(vm inventory.VM) bool {
	return vm.Workspace != "" && vm.State == inventory.StateActive
}

// vmActions returns the actions available for vm, in key bar order, without the ones
// this UI does not offer.
func (o *Overview) vmActions(vm inventory.VM) []string {
	actions := vmStateActions(vm)
	if o.withoutZed {
		actions = slices.DeleteFunc(actions, func(action string) bool { return action == ActionZed })
	}
	return actions
}

// vmStateActions returns the actions the state of vm allows, in key bar order.
func vmStateActions(vm inventory.VM) []string {
	switch {
	case !hasProject(vm) && vm.Err != nil:
		return nil // Could not be scanned: never destroyed by the UI.
	case !hasProject(vm) && vm.Running():
		return []string{ActionShell, ActionDestroy}
	case !hasProject(vm):
		return []string{ActionDestroy}
	case vm.Running() && vm.SetupPending:
		// The start that booted the VM did not finish: starting again completes it.
		return []string{ActionStart, ActionStop, ActionRestart, ActionShell, ActionZed, ActionPush, ActionFetch, actReview, ActionGitPush, ActionConfig, ActionMount, ActionUnmount}
	case vm.Running():
		return []string{ActionStop, ActionRestart, ActionShell, ActionZed, ActionPush, ActionFetch, actReview, ActionGitPush, ActionConfig, ActionMount, ActionUnmount}
	default:
		return []string{ActionStart, ActionBuild, actReview, ActionGitPush, ActionConfig, ActionDestroy}
	}
}

// vmFor returns the selected VM if action is available for it. Otherwise it explains
// in the status why not.
func (o *Overview) vmFor(action string) (inventory.VM, bool) {
	vm, ok := o.selected()
	if !ok {
		o.setStatus("no VM selected")
		return vm, false
	}
	if slices.Contains(o.vmActions(vm), action) {
		return vm, true
	}
	switch {
	case action == ActionZed && o.withoutZed:
		o.setStatus("no zed over SSH: it would open on this host, not on your computer")
	case vm.Workspace == "":
		o.setStatus("VM " + vm.Name + " has no project folder")
	case vm.State == inventory.StateOrphaned:
		o.setStatus("VM " + vm.Name + " is orphaned – D destroys it, x prunes all orphaned VMs")
	case vm.Err != nil:
		o.setStatus("VM " + vm.Name + ": " + termsafe.Line(vm.Reason))
	case vm.State == inventory.StateUnknown:
		o.setStatus("VM " + vm.Name + ": " + termsafe.Line(vm.Reason) + " – D destroys it")
	case vm.Running():
		o.setStatus("VM " + vm.Name + " is running")
	default:
		o.setStatus("VM " + vm.Name + " is not running")
	}
	return vm, false
}

// startOrStop returns ActionStop if the selected VM is running, otherwise ActionStart.
func (o *Overview) startOrStop() string {
	vm, ok := o.selected()
	if ok && vm.Running() {
		return ActionStop
	}
	return ActionStart
}

// keepInfos drops the infos of VMs that are gone in inv or whose name now belongs to
// another project; the others stay shown until the new scan's info arrives.
func (o *Overview) keepInfos(inv *inventory.Inventory) {
	kept := make(map[string]VMInfo, len(inv.VMs))
	for _, vm := range inv.VMs {
		info, ok := o.infos[vm.Name]
		if !ok {
			continue
		}
		old, found := o.vmByName(vm.Name)
		if found && old.Workspace == vm.Workspace {
			kept[vm.Name] = info
		}
	}
	o.infos = kept
}

// initialVM returns the index of the VM named name, else of the first VM of the project
// folder workspace, else -1.
func initialVM(vms []inventory.VM, name, workspace string) int {
	if name != "" {
		i := slices.IndexFunc(vms, func(vm inventory.VM) bool { return vm.Name == name })
		if i >= 0 {
			return i
		}
	}
	if workspace != "" {
		return slices.IndexFunc(vms, func(vm inventory.VM) bool { return vm.Workspace == workspace })
	}
	return -1
}

// selected returns the selected VM.
func (o *Overview) selected() (inventory.VM, bool) {
	if o.inv == nil || o.vm >= len(o.inv.VMs) {
		return inventory.VM{}, false
	}
	return o.inv.VMs[o.vm], true
}

// vmByName returns the VM with the given name from the last scan.
func (o *Overview) vmByName(name string) (inventory.VM, bool) {
	if o.inv == nil {
		return inventory.VM{}, false
	}
	for _, vm := range o.inv.VMs {
		if vm.Name == name {
			return vm, true
		}
	}
	return inventory.VM{}, false
}

// selectVM selects the VM at index i and shows its output and logs.
func (o *Overview) selectVM(i int) {
	if o.inv == nil || i < 0 || i >= len(o.inv.VMs) {
		return
	}
	o.vm, o.showHost = i, false
	if o.mode != outputJob {
		o.loadLog()
	}
}

// runVMJob runs an action for the selected VM in the background.
func (o *Overview) runVMJob(action string, after func() tea.Cmd) tea.Cmd {
	vm, ok := o.vmFor(action)
	if !ok {
		return nil
	}
	return o.startJob(vm.Name, action, &vm, after)
}

// appendSyncNotes adds the reminders of work left in the VM (syncNotes) to the output of a
// stop or restart, if its job started, i.e. replaced before. Nothing is lost by stopping;
// the reminder is the last chance to notice it before the VM is gone from sight.
func (o *Overview) appendSyncNotes(name string, before *job) {
	if o.jobs[name] == nil || o.jobs[name] == before { // Not started (busy or failed).
		return
	}
	for _, note := range o.syncNotes(o.infos[name]) {
		o.appendOutput(name, note)
	}
}

// askGrowDataDisk opens the data disk question before a start or restart of the selected
// VM if vm.dataDisk of the repository config is larger than its data disk. That value may
// come from the VM, so kastl start grows the disk only once confirmed (it cannot ask in a
// job). It reports whether the question was opened.
func (o *Overview) askGrowDataDisk(action string) bool {
	vm, ok := o.selected()
	if !ok || !slices.Contains(o.vmActions(vm), action) || o.busy(vm.Name) {
		return false // The job start explains why not.
	}
	if action == ActionStart && vm.Running() {
		return false // Completes the setup, the disk is in use.
	}
	res := vm.Resources
	if res.DataDiskGrowTo == 0 {
		return false
	}
	o.grow = &growPrompt{vm: vm.Name, action: action, from: res.DataDiskGrowFrom, to: res.DataDiskGrowTo}
	return true
}

// growKey handles a key while the data disk question is open.
func (o *Overview) growKey(key string) tea.Cmd {
	switch key {
	case "y", "Y":
		return o.do(actConfirm)
	case "n", "N":
		return o.do(actKeepSize)
	case "esc", "q", "ctrl+c":
		return o.do(actCancel)
	}
	return nil
}

// confirmGrow runs the start or restart the data disk question was opened for, growing the
// disk if grow is set.
func (o *Overview) confirmGrow(grow bool) tea.Cmd {
	prompt := o.grow
	o.grow = nil
	vm, ok := o.promptVM(prompt.vm, prompt.action)
	if !ok || o.busy(vm.Name) {
		return nil
	}
	opts := StartOptions{Restart: prompt.action == ActionRestart, Rebuild: prompt.rebuild}
	if grow {
		opts.GrowDataDisk = prompt.to
	} else {
		opts.KeepDataDisk = true
	}
	return o.runStartJob(vm, opts)
}

// runStartJob runs a start or restart of vm with opts; a restart reminds of the work left
// in the VM.
func (o *Overview) runStartJob(vm inventory.VM, opts StartOptions) tea.Cmd {
	action := ActionStart
	if opts.Restart {
		action = ActionRestart
	}
	name := action + " " + vm.Name
	if opts.Rebuild {
		name += " --rebuild"
	}
	if opts.GrowDataDisk > 0 {
		name += " (data disk → " + humanSize(opts.GrowDataDisk) + ")"
	}
	cmd, err := o.backend.StartCommand(vm, opts)
	if err != nil {
		o.setStatus(termsafe.Line(err.Error()))
		return nil
	}
	before := o.jobs[vm.Name]
	run := o.runJob(vm.Name, action, name, cmd, nil)
	if opts.Restart {
		o.appendSyncNotes(vm.Name, before)
	}
	return run
}

// askRestart opens the restart dialog for the selected (running) VM.
func (o *Overview) askRestart() {
	vm, ok := o.vmFor(ActionRestart)
	if !ok || o.busy(vm.Name) {
		return
	}
	o.restart = &restartPrompt{vm: vm.Name}
}

// restartKey handles a key while the restart dialog is open.
func (o *Overview) restartKey(key string) tea.Cmd {
	switch key {
	case "esc", "n", "N", "q", "ctrl+c":
		return o.do(actCancel)
	case "enter", "y", "Y":
		return o.do(actConfirm)
	case "b":
		return o.do(actRebuild)
	}
	return nil
}

// confirmRestart restarts the VM of the restart dialog, after the data disk question if
// vm.dataDisk of the repository config asks for a larger disk.
func (o *Overview) confirmRestart() tea.Cmd {
	prompt := o.restart
	o.restart = nil
	vm, ok := o.promptVM(prompt.vm, ActionRestart)
	if !ok || o.busy(vm.Name) {
		return nil
	}
	if res := vm.Resources; res.DataDiskGrowTo > 0 {
		o.grow = &growPrompt{vm: vm.Name, action: ActionRestart, from: res.DataDiskGrowFrom, to: res.DataDiskGrowTo,
			rebuild: prompt.rebuild}
		return nil
	}
	return o.runStartJob(vm, StartOptions{Restart: true, Rebuild: prompt.rebuild})
}

// startReview fetches the VM commits and opens the merge review. A stopped VM is
// reviewed with the last fetched state.
func (o *Overview) startReview() tea.Cmd {
	vm, ok := o.vmFor(actReview)
	if !ok || o.busy(vm.Name) {
		// A running job (e.g. destroy, recreate) may be changing the project's repository.
		return nil
	}
	if pending, ok := o.takePendingReview(vm); ok {
		// Loaded while the user was doing something else (see showReview).
		pending.keys = o.keyPresses
		o.showReview(pending)
		return nil
	}
	if candidates := o.infos[vm.Name].MergeCandidates(); len(candidates) > 1 {
		o.pick = &pickPrompt{vm: vm.Name, branches: candidates}
		return nil
	}
	return o.reviewBranch(vm, "")
}

// reviewBranch fetches the VM commits (if the VM runs) and opens the review of the VM
// branch ("": the default, VMInfo.ReviewBranch after the fetch).
func (o *Overview) reviewBranch(vm inventory.VM, branch string) tea.Cmd {
	if !vm.Running() {
		return o.openReviewWithNote(vm.Name, branch, "VM "+vm.Name+" is not running – reviewing the last fetched state", o.keyPresses)
	}
	name := vm.Name
	keys := o.keyPresses // Keys pressed during the fetch count as doing something else.
	return o.startJob(name, ActionFetch, &vm, func() tea.Cmd { return o.openReviewWithNote(name, branch, "", keys) })
}

// pickKey handles the keys of the branch choice: arrows or j/k move, 1–9 pick directly.
func (o *Overview) pickKey(key string) tea.Cmd {
	switch key {
	case "esc", "n", "N", "q", "ctrl+c":
		return o.do(actCancel)
	case "enter", "y", "Y":
		return o.do(actConfirm)
	case "down", "j":
		o.pick.cursor = min(o.pick.cursor+1, len(o.pick.branches)-1)
	case "up", "k":
		o.pick.cursor = max(o.pick.cursor-1, 0)
	default:
		n, err := strconv.Atoi(key)
		if err == nil && n >= 1 && n <= len(o.pick.branches) {
			o.pick.cursor = n - 1
			return o.do(actConfirm)
		}
	}
	return nil
}

// confirmPick reviews the chosen branch, unless the VM went away, cannot be reviewed any
// more or got busy meanwhile.
func (o *Overview) confirmPick() tea.Cmd {
	prompt := o.pick
	o.pick = nil
	vm, ok := o.promptVM(prompt.vm, actReview)
	if !ok || o.busy(vm.Name) {
		return nil
	}
	return o.reviewBranch(vm, prompt.branches[prompt.cursor])
}

// takePendingReview returns the pending review if it is still the review of vm: the same
// VM name and project folder (names are reused after a destroy), set aside less than
// pendingReviewTTL ago, and pinned to the commit the host branch still points to (if
// known). Otherwise the pending review is dropped.
func (o *Overview) takePendingReview(vm inventory.VM) (reviewReadyMsg, bool) {
	pending := o.pendingReview
	if pending == nil || pending.name != vm.Name {
		return reviewReadyMsg{}, false // Another VM's review stays pending.
	}
	o.pendingReview = nil
	head := o.infos[vm.Name].Head
	switch {
	case pending.review == nil, pending.workspace != vm.Workspace:
		return reviewReadyMsg{}, false
	case o.now().Sub(pending.readyAt) >= pendingReviewTTL:
		return reviewReadyMsg{}, false
	case head != "" && pending.review.src.Base != head:
		return reviewReadyMsg{}, false // The branch moved: the merge would fail.
	}
	return *pending, true
}

// changesReview reports whether a job of action may change what the review of its VM
// shows, so that a review loaded before must not be opened any more.
func changesReview(action string) bool {
	switch action {
	case ActionDestroy, ActionRecreate, ActionFetch, ActionPush, ActionPushSwitch:
		return true
	}
	return false
}

// dropPendingReview forgets the pending review of the named VM.
func (o *Overview) dropPendingReview(name string) {
	if o.pendingReview != nil && o.pendingReview.name == name {
		o.pendingReview = nil
	}
}

// runInteractive suspends the UI for an interactive action of the selected VM: a shell or
// the editor for its local config override.
func (o *Overview) runInteractive(action string) tea.Cmd {
	vm, ok := o.vmFor(action)
	if !ok || o.busy(vm.Name) {
		// Like every VM action while a job of the VM runs (e.g. editing the override
		// during a start, or a shell during a destroy).
		return nil
	}
	cmd, err := o.backend.Command(action, &vm)
	if err != nil {
		o.setStatus(termsafe.Line(err.Error()))
		return nil
	}
	return tea.ExecProcess(cmd, func(err error) tea.Msg { return execDoneMsg{action: action, err: err} })
}

// askDestroy opens the destroy confirmation for the selected VM.
func (o *Overview) askDestroy() {
	vm, ok := o.vmFor(ActionDestroy)
	if !ok || o.busy(vm.Name) {
		return
	}
	o.destroy = &destroyPrompt{vm: vm.Name, withoutProject: !hasProject(vm)}
}

// askBuild opens the build dialog for the selected (stopped) VM.
func (o *Overview) askBuild() {
	vm, ok := o.vmFor(ActionBuild)
	if !ok || o.busy(vm.Name) {
		return
	}
	o.build = &buildPrompt{vm: vm.Name}
}

// askGitPush opens the git push confirmation for the project of the selected VM, if
// its current branch has commits to push.
func (o *Overview) askGitPush() {
	vm, ok := o.vmFor(ActionGitPush)
	if !ok || o.busy(vm.Name) {
		return
	}
	info, ok := o.infos[vm.Name]
	switch {
	case !ok || info.Branch == "":
		o.setStatus("no branch checked out in " + termsafe.Line(vm.Workspace))
		return
	case info.PushRemote == "":
		o.setStatus(termsafe.Line(info.Branch) + " has no upstream and the project has no origin remote")
		return
	case info.Unpushed == 0:
		o.setStatus("nothing to push: " + termsafe.Line(info.Branch) + " is pushed to " + termsafe.Line(orDash(info.Upstream)))
		return
	case info.Upstream != "" && strings.TrimPrefix(info.Upstream, info.PushRemote+"/") != info.Branch:
		// A plain git push (push.default=simple) refuses this too: it is not obvious where
		// the commits should go.
		o.setStatus(termsafe.Line(info.Branch) + " tracks " + termsafe.Line(info.Upstream) + " under another name – push it from a terminal")
		return
	}
	o.gitPush = &gitPushPrompt{vm: vm.Name, info: info}
}

// confirmKey handles a key while the git push or cancel confirmation is open.
func (o *Overview) confirmKey(key string) tea.Cmd {
	switch key {
	case "y", "Y", "enter":
		return o.do(actConfirm)
	case "n", "N", "esc", "q", "ctrl+c":
		return o.do(actCancel)
	}
	return nil
}

// cancelableJob returns the key and job of the selected VM if that job may be cancelled.
func (o *Overview) cancelableJob() (string, *job, bool) {
	vm, ok := o.selected()
	if !ok {
		return "", nil, false
	}
	j := o.jobs[vm.Name]
	if j == nil || !cancelable(j.action) || j.cancelled {
		return "", nil, false
	}
	return vm.Name, j, true
}

// askCancelJob opens the confirmation to cancel the running job of the selected VM.
func (o *Overview) askCancelJob() {
	key, j, ok := o.cancelableJob()
	if ok {
		o.cancel = &cancelPrompt{key: key, job: j}
		return
	}
	vm, selected := o.selected()
	switch {
	case !selected || o.jobs[vm.Name] == nil:
		o.setStatus("nothing to cancel")
	case o.jobs[vm.Name].cancelled:
		o.setStatus(o.jobs[vm.Name].name + " is being cancelled")
	default:
		o.setStatus(o.jobs[vm.Name].name + " cannot be cancelled")
	}
}

// askStop opens the stop confirmation for the selected VM.
func (o *Overview) askStop() {
	vm, ok := o.vmFor(ActionStop)
	if !ok || o.busy(vm.Name) {
		return
	}
	o.stop = &stopPrompt{vm: vm.Name}
}

// confirmStop stops the VM the confirmation was opened for, unless it stopped, went away
// or got busy meanwhile.
func (o *Overview) confirmStop() tea.Cmd {
	prompt := o.stop
	o.stop = nil
	vm, ok := o.promptVM(prompt.vm, ActionStop)
	if !ok || o.busy(vm.Name) {
		return nil
	}
	before := o.jobs[vm.Name]
	cmd := o.startJob(vm.Name, ActionStop, &vm, nil)
	o.appendSyncNotes(vm.Name, before)
	return cmd
}

// followHint tells how to bring the VM to the host branch into after merging another VM
// branch into it, for when the UI does not ask (or the user declined).
func followHint(into string) string {
	return "if the VM still works on the merged branch: 'kastl push --switch' brings it to " + termsafe.Line(into)
}

// askFollow opens the question whether to push the host branch and switch the VM to it
// after a merge of another VM branch: the VM would otherwise go on committing to a branch
// the host does not have. Only for a running VM (a stopped one cannot be pushed to). The
// merge ends at any time, so with a dialog or review open, or with a job of the VM
// running, a status hint takes the place of the dialog: it would take the user's keys.
func (o *Overview) askFollow(msg mergeDoneMsg) {
	if msg.branch == "" || msg.into == "" || msg.branch == msg.into {
		return
	}
	vm, ok := o.vmByName(msg.key)
	if !ok || !vm.Running() {
		return
	}
	if o.review != nil || o.dialogOpen() || o.jobs[vm.Name] != nil {
		o.setStatus("merged – " + followHint(msg.into))
		o.appendOutput(msg.key, o.status)
		return
	}
	o.follow = &followPrompt{vm: vm.Name, branch: msg.branch, into: msg.into}
}

// confirmFollow pushes the host branch into the VM and switches the VM to it, unless the
// VM went away, stopped or got busy meanwhile. The command checks in the VM that nothing
// gets lost or hidden and fails otherwise (kastl push --switch).
func (o *Overview) confirmFollow() tea.Cmd {
	prompt := o.follow
	o.follow = nil
	vm, ok := o.promptVM(prompt.vm, ActionPush)
	if !ok || o.busy(vm.Name) {
		return nil
	}
	if info, known := o.infos[vm.Name]; known && info.Branch != "" && info.Branch != prompt.into {
		// The command pushes the branch checked out now, not the one the dialog named.
		o.setStatus("the host switched to " + termsafe.Line(info.Branch) + " meanwhile – not pushed")
		return nil
	}
	return o.startJob(vm.Name, ActionPushSwitch, &vm, nil)
}

// confirmCancelJob cancels the job the confirmation was opened for, unless it ended meanwhile.
func (o *Overview) confirmCancelJob() tea.Cmd {
	prompt := o.cancel
	o.cancel = nil
	if o.jobs[prompt.key] != prompt.job {
		o.setStatus(prompt.job.name + " has finished already")
		return nil
	}
	return o.cancelJob(prompt.key)
}

// confirmGitPush pushes the current branch of the VM's project.
func (o *Overview) confirmGitPush() tea.Cmd {
	prompt := o.gitPush
	o.gitPush = nil
	vm, ok := o.vmByName(prompt.vm)
	if !ok {
		o.setStatus("VM " + prompt.vm + " no longer exists")
		return nil
	}
	if o.busy(vm.Name) {
		return nil
	}
	// Exactly what the dialog showed: plain 'git push' would follow push.default,
	// pushRemote or a branch switched meanwhile. Checking that runs git, so the command is
	// prepared in the background (gitPushReadyMsg).
	backend := o.backend
	push := GitPush{Branch: prompt.info.Branch, Remote: prompt.info.PushRemote, Upstream: prompt.info.Upstream, Head: prompt.info.Head}
	return func() tea.Msg {
		cmd, err := backend.GitPushCommand(vm, push)
		return gitPushReadyMsg{key: vm.Name, cmd: cmd, err: err}
	}
}

// startGitPush runs a git push prepared by confirmGitPush on the terminal: the UI is
// suspended meanwhile, so ssh and git can ask for a key passphrase, a password or an
// unknown host key (a background job has no terminal to ask on), and Ctrl-C stops the
// push. Its output is shown in [3] afterwards (finishGitPush).
func (o *Overview) startGitPush(msg gitPushReadyMsg) tea.Cmd {
	if msg.err != nil {
		o.setStatus(termsafe.Line(msg.err.Error()))
		return nil
	}
	if o.busy(msg.key) {
		return nil
	}
	// Runs git itself, in the project folder; arguments come from the host repository.
	title := "$ " + termsafe.Line(strings.Join(msg.cmd.Args, " "))
	run := &terminalCommand{cmd: msg.cmd, title: title}
	name := "git push " + msg.key
	if o.quitting {
		// The user went on working, like a job started meanwhile (runJob).
		o.quitting = false
		o.setStatus("quitting aborted: " + name + " started")
	}
	return o.exec(run, func(err error) tea.Msg {
		if run.ran {
			// err may only say that the UI could not take the terminal back: the push
			// itself succeeded or failed with run.err.
			err = run.err
		}
		return gitPushDoneMsg{key: msg.key, name: name, title: title, output: run.lines(), err: err}
	})
}

// buildKey handles a key while the build dialog is open.
func (o *Overview) buildKey(key string) tea.Cmd {
	switch key {
	case "esc", "q", "ctrl+c":
		return o.do(actCancel)
	case "enter":
		return o.do(actConfirm)
	case "c":
		return o.do(actNoCache)
	case "u":
		return o.do(actPull)
	}
	return nil
}

// confirmBuild builds the root disk of the VM with the chosen options.
func (o *Overview) confirmBuild() tea.Cmd {
	prompt := o.build
	o.build = nil
	vm, ok := o.promptVM(prompt.vm, ActionBuild)
	if !ok {
		return nil
	}
	if o.busy(vm.Name) {
		return nil
	}
	cmd, err := o.backend.BuildCommand(vm, prompt.opts)
	if err != nil {
		o.setStatus(termsafe.Line(err.Error()))
		return nil
	}
	name := ActionBuild + " " + vm.Name
	if prompt.opts.NoCache {
		name += " --no-cache"
	}
	if prompt.opts.Pull {
		name += " --pull"
	}
	return o.runJob(vm.Name, ActionBuild, name, cmd, nil)
}

// destroyKey handles a key while the destroy confirmation is open.
func (o *Overview) destroyKey(key string) tea.Cmd {
	switch key {
	case "esc", "ctrl+c":
		return o.do(actCancel)
	case "enter":
		return o.do(actConfirm)
	case "tab":
		// Letters go into the name, so the option is toggled with tab.
		return o.do(actRecreate)
	case "backspace":
		typed := []rune(o.destroy.typed)
		if len(typed) > 0 {
			o.destroy.typed = string(typed[:len(typed)-1])
		}
	default:
		// VM names are printable ASCII; anything else (named keys, control) is ignored.
		if len(key) == 1 && key[0] > ' ' && key[0] < 0x7f {
			o.destroy.typed += key
		}
	}
	return nil
}

// confirmDestroy destroys the VM if its name was typed correctly.
func (o *Overview) confirmDestroy() tea.Cmd {
	prompt := o.destroy
	if prompt.typed != prompt.vm {
		o.setStatus("type " + prompt.vm + " to confirm")
		return nil
	}
	o.destroy = nil
	vm, ok := o.promptVM(prompt.vm, ActionDestroy)
	if !ok {
		return nil
	}
	action := ActionDestroy
	if prompt.recreate {
		action = ActionRecreate
	}
	return o.startJob(vm.Name, action, &vm, nil)
}

// openReviewWithNote opens the merge review of the VM branch ("": the default) of the named
// VM and shows note in the status
// (keys: keyPresses when the user asked for it)
// once it is open. Reading the commits runs git, so the review is prepared in the
// background (reviewReadyMsg) instead of blocking the UI.
func (o *Overview) openReviewWithNote(name, branch, note string, keys int) tea.Cmd {
	if o.review != nil {
		o.setStatus("close the open review first")
		return nil
	}
	vm, ok := o.vmByName(name)
	if !ok {
		o.setStatus("VM " + name + " no longer exists")
		return nil
	}
	backend := o.backend
	o.setStatus("loading the review of " + name + "…")
	o.pendingReview = nil // Superseded.

	return func() tea.Msg {
		plan, err := backend.Review(vm, branch)
		if err != nil {
			return reviewReadyMsg{name: name, workspace: vm.Workspace, err: err, keys: keys}
		}
		r, err := NewMergeReview(plan.Source, plan.Title)
		return reviewReadyMsg{name: name, workspace: vm.Workspace, note: note, review: r, merge: plan.Merge,
			branch: plan.Branch, into: plan.Into, err: err, keys: keys}
	}
}

// showReview opens a review prepared by openReviewWithNote.
func (o *Overview) showReview(msg reviewReadyMsg) {
	switch {
	case msg.err != nil:
		o.setStatus(termsafe.Line(msg.err.Error()))
		return
	case len(msg.review.commits) == 0:
		o.setStatus("no new commits in VM " + msg.name)
		return
	case o.review != nil || o.dialogOpen() || msg.keys != o.keyPresses:
		// The user did something else meanwhile: opening it now would hand their next keys
		// (e.g. enter, or a VM name typed into the destroy dialog) to the review.
		msg.readyAt = o.now()
		o.pendingReview = &msg
		o.setStatus("review of " + msg.name + " is ready – select it and press m to open it")
		return
	}

	r, name, merge := msg.review, msg.name, msg.merge
	branch, into := msg.branch, msg.into
	r.onExit = func(merged bool) tea.Cmd {
		o.review = nil
		if !merged {
			return nil
		}
		// Not a job, but quitting and other actions of the VM wait for it (busy, quit).
		o.merging[name] = true
		return func() tea.Msg {
			// No timeout: killing git merge or LFS halfway through the checkout would leave
			// a half-updated work tree. Quitting waits for the merge (merging).
			return mergeDoneMsg{key: name, branch: branch, into: into, err: merge(context.Background())}
		}
	}
	o.pendingReview = nil
	o.review = r
	o.setStatus(msg.note)
	if o.quitting {
		// The user went on working, like a job started meanwhile (runJob).
		o.quitting = false
		o.setStatus("quitting aborted: review of " + name + " opened")
	}
	r.Update(tea.WindowSizeMsg{Width: o.width, Height: o.height})
}

// dialogOpen reports whether a dialog or the help takes the keys.
func (o *Overview) dialogOpen() bool {
	return o.help || o.destroy != nil || o.build != nil || o.grow != nil || o.gitPush != nil || o.cancel != nil ||
		o.stop != nil || o.restart != nil || o.pick != nil || o.follow != nil || o.mount != nil || o.unmount != nil ||
		o.confirmQuit || o.confirmPrune
}

// updateCPU computes the CPU usage of each VM from the previous and current scan.
func (o *Overview) updateCPU() {
	for _, vm := range o.inv.VMs {
		prev, ok := o.prevRes[vm.Name]
		o.cpu[vm.Name] = -1
		if ok {
			o.cpu[vm.Name] = inventory.CPUPercent(prev, vm.Resources)
		}
		o.prevRes[vm.Name] = vm.Resources
	}
}

// move moves the selection or scrolls the output.
func (o *Overview) move(delta int) {
	switch o.focus {
	case paneVMs, paneDetails:
		if o.inv != nil && len(o.inv.VMs) > 0 {
			o.selectVM(max(min(o.vm+delta, len(o.inv.VMs)-1), 0))
		}
	case paneOutput:
		o.scrollOutput(delta)
	}
}

// click handles a left click.
func (o *Overview) click(x, y int) tea.Cmd {
	if o.dialogOpen() && !o.help {
		dialogFn := o.pruneDialog
		switch {
		case o.destroy != nil:
			dialogFn = o.destroyDialog
		case o.build != nil:
			dialogFn = o.buildDialog
		case o.grow != nil:
			dialogFn = o.growDialog
		case o.gitPush != nil:
			dialogFn = o.gitPushDialog
		case o.confirmQuit:
			dialogFn = o.quitDialog
		case o.cancel != nil:
			dialogFn = o.cancelDialog
		case o.stop != nil:
			dialogFn = o.stopDialog
		case o.follow != nil:
			dialogFn = o.followDialog
		case o.restart != nil:
			dialogFn = o.restartDialog
		case o.pick != nil:
			dialogFn = o.pickDialog
		case o.mount != nil:
			dialogFn = o.mountDialog
		case o.unmount != nil:
			dialogFn = o.unmountDialog
		}
		_, buttons, row := dialogFn()
		if y == row {
			if action := hitButton(buttons, x); action != "" {
				return o.do(action)
			}
		}
		return nil
	}
	if o.help {
		o.help = false
		return nil
	}
	if y == o.height-1 {
		if action := hitButton(o.footerButtons(), x); action != "" {
			return o.do(action)
		}
		return nil
	}

	l := o.layout()
	switch {
	case l.vms.contains(x, y):
		o.focus = paneVMs
		if row := l.vms.innerRow(y); row >= 0 {
			o.selectVM(o.vmOff + row)
		}
	case l.details.contains(x, y):
		o.focus = paneDetails
	case l.output.contains(x, y):
		o.focus = paneOutput
	}
	return nil
}

// wheel scrolls the panel under the mouse.
func (o *Overview) wheel(x, y, dir int) {
	l := o.layout()
	if l.vms.contains(x, y) {
		o.focus = paneVMs
		o.move(dir)
		return
	}
	o.scrollOutput(dir * wheelStep)
}

// ErrNoVM is returned by backends when an action needs a VM but none was given.
var ErrNoVM = errors.New("no VM selected")

// quit ends the UI. Jobs write their output into a pipe of the UI, so ending it while they
// run would kill them with SIGPIPE at their next line, halfway through. Uncancelable jobs
// (destroy, prune, stop …) therefore block quitting; cancelable ones are cancelled after a
// confirmation and the UI quits once they ended. While they are being cancelled, quitting
// again quits at once, unless a job runs that was not cancelled.
func (o *Overview) quit() tea.Cmd {
	var blocking []string
	for _, j := range o.jobs {
		if !cancelable(j.action) {
			blocking = append(blocking, j.name)
		}
	}
	// Cancelable jobs are cancelled after a confirmation first (below); never cut off.
	onlyMerges := len(o.jobs) == 0
	for name := range o.merging {
		blocking = append(blocking, "merge "+name)
	}
	if len(blocking) > 0 {
		// Also while quitting: jobs started after the confirmation must not die halfway.
		slices.Sort(blocking)
		if onlyMerges {
			// A merge cannot be cancelled and has no timeout; it may hang (a hook, LFS).
			if !o.forceQuitArmedAt.IsZero() && o.now().Sub(o.forceQuitArmedAt) < statusTTL {
				return tea.Quit
			}
			o.forceQuitArmedAt = o.now()
			o.setStatus("wait for " + strings.Join(blocking, ", ") +
				" to finish, or quit again to leave anyway (the merge may be cut off)")
			return nil
		}
		o.setStatus("wait for " + strings.Join(blocking, ", ") + " to finish before quitting")
		return nil
	}
	if len(o.jobs) == 0 || (o.quitting && o.allJobsCancelled()) {
		return tea.Quit
	}
	o.confirmQuit = true
	return nil
}

// allJobsCancelled reports whether every running job is being cancelled.
func (o *Overview) allJobsCancelled() bool {
	for _, j := range o.jobs {
		if !j.cancelled {
			return false
		}
	}
	return true
}

// quitDone reports whether the UI quits now: it is quitting and no job or merge runs
// any more (their output pipe or git work would be cut off).
func (o *Overview) quitDone() bool {
	// An open review means the user went on working: quitting would lose its seen marks.
	return o.quitting && len(o.jobs) == 0 && len(o.merging) == 0 && o.review == nil
}

// runningJobNames returns the names of the running jobs, sorted.
func (o *Overview) runningJobNames() []string {
	names := make([]string, 0, len(o.jobs))
	for _, j := range o.jobs {
		names = append(names, j.name)
	}
	slices.Sort(names)
	return names
}

// confirmQuitJobs cancels all running jobs and quits once they ended (see finishJob).
func (o *Overview) confirmQuitJobs() tea.Cmd {
	o.confirmQuit = false
	o.quitting = true
	if o.quitDone() {
		return tea.Quit
	}
	var cmds []tea.Cmd
	for key, j := range o.jobs {
		if !j.cancelled {
			cmds = append(cmds, o.cancelJob(key))
		}
	}
	o.setStatus("cancelling running jobs before quitting… (q: quit now)")
	return tea.Batch(cmds...)
}

// promptVM returns the VM a dialog was opened for if action is still possible for it.
// The VM may have changed while the dialog was open (e.g. started from a terminal, which
// a destroy would stop first); the dialog then ends without running the action.
func (o *Overview) promptVM(name, action string) (inventory.VM, bool) {
	vm, ok := o.vmByName(name)
	switch {
	case !ok:
		o.setStatus("VM " + name + " no longer exists")
		return vm, false
	case !slices.Contains(o.vmActions(vm), action):
		state := "not running"
		if vm.Running() {
			state = "running"
		}
		o.setStatus("VM " + name + " is " + state + " now – " + action + " cancelled")
		return vm, false
	}
	return vm, true
}
