package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/review"
	"github.com/kastl-dev/kastl/internal/state"
)

// fakeBackend records actions and runs shell commands instead of kastl.
type fakeBackend struct {
	inv     *inventory.Inventory
	infos   map[string]VMInfo
	actions []string
	// reviewed records the branch arguments of Review calls.
	reviewed []string
	repo     string
	merged   bool
	// mergeCtx is the context the last merge ran with.
	mergeCtx context.Context
	// scripts replace the shell script of an action (key: action).
	scripts map[string]string
	// pushes records the confirmed git pushes.
	pushes []GitPush
	// terminal records what commands run on the terminal (exec) printed there.
	terminal bytes.Buffer
	// infoSelected records the VMs Info was called for as selected (Info runs in parallel).
	infoSelected   []string
	infoSelectedMu sync.Mutex
}

// exec runs a command like tea.Exec, but synchronously and with f.terminal as terminal.
func (f *fakeBackend) exec(c tea.ExecCommand, fn tea.ExecCallback) tea.Cmd {
	return func() tea.Msg {
		c.SetStdin(nil)
		c.SetStdout(&f.terminal)
		c.SetStderr(&f.terminal)
		return fn(c.Run())
	}
}

func (f *fakeBackend) Scan(context.Context) (*inventory.Inventory, error) { return f.inv, nil }

func (f *fakeBackend) Info(_ context.Context, vm inventory.VM, selected bool) VMInfo {
	if selected {
		f.infoSelectedMu.Lock()
		f.infoSelected = append(f.infoSelected, vm.Name)
		f.infoSelectedMu.Unlock()
	}
	info, ok := f.infos[vm.Name]
	if !ok {
		return UnknownVMInfo()
	}
	return info
}

func (f *fakeBackend) Command(action string, vm *inventory.VM) (*exec.Cmd, error) {
	name := action
	if vm != nil {
		name += " " + vm.Name
	}
	f.actions = append(f.actions, name)
	if script, ok := f.scripts[action]; ok {
		return exec.Command("sh", "-c", script), nil
	}
	if action == ActionStop {
		return exec.Command("sh", "-c", "echo stopping; exit 3"), nil
	}
	return exec.Command("sh", "-c", "echo line one; echo 'line two \x1b[2J'"), nil
}

func (f *fakeBackend) GitPushCommand(vm inventory.VM, push GitPush) (*exec.Cmd, error) {
	f.actions = append(f.actions, ActionGitPush+" "+vm.Name)
	f.pushes = append(f.pushes, push)
	if script, ok := f.scripts[ActionGitPush]; ok {
		return exec.Command("sh", "-c", script), nil
	}
	return exec.Command("sh", "-c", "echo pushed"), nil
}

func (f *fakeBackend) BuildCommand(vm inventory.VM, opts BuildOptions) (*exec.Cmd, error) {
	name := "build " + vm.Name
	if opts.NoCache {
		name += " --no-cache"
	}
	if opts.Pull {
		name += " --pull"
	}
	f.actions = append(f.actions, name)
	return exec.Command("sh", "-c", "echo building"), nil
}

func (f *fakeBackend) StartCommand(vm inventory.VM, opts StartOptions) (*exec.Cmd, error) {
	name := ActionStart + " " + vm.Name
	if opts.Restart {
		name = ActionRestart + " " + vm.Name
	}
	if opts.Rebuild {
		name += " --rebuild"
	}
	if opts.GrowDataDisk > 0 {
		name += fmt.Sprintf(" --grow-data-disk %d", opts.GrowDataDisk)
	}
	if opts.KeepDataDisk {
		name += " --keep-data-disk"
	}
	f.actions = append(f.actions, name)
	return exec.Command("sh", "-c", "echo starting"), nil
}

func (f *fakeBackend) Review(_ inventory.VM, branch string) (ReviewPlan, error) {
	f.reviewed = append(f.reviewed, branch)
	if f.repo == "" {
		return ReviewPlan{}, errors.New("no repo")
	}
	if branch == "" {
		branch = "main"
	}
	return ReviewPlan{Source: review.Source{Dir: f.repo, Base: "HEAD", Head: "vm"}, Title: "proj · main ← vm",
		Branch: branch, Into: "main",
		Merge: func(ctx context.Context) error { f.merged, f.mergeCtx = true, ctx; return nil }}, nil
}

func newFakeInventory(t *testing.T) *inventory.Inventory {
	roots := state.Roots{Data: t.TempDir(), Runtime: t.TempDir()}
	return &inventory.Inventory{VMs: []inventory.VM{
		{Name: "proj", Paths: roots.Paths("proj"), Workspace: "/work/proj", State: inventory.StateActive, PID: 4242, DiskBytes: 3 << 30},
		{Name: "old", Paths: roots.Paths("old"), Workspace: "/gone", State: inventory.StateOrphaned, Reason: "workspace no longer exists"},
		{Name: "idle", Paths: roots.Paths("idle"), Workspace: "/work/idle", State: inventory.StateActive},
	}}
}

// selectByName selects the named VM like a click in the list.
func selectByName(t *testing.T, o *Overview, name string) {
	t.Helper()
	for i, vm := range o.inv.VMs {
		if vm.Name == name {
			o.selectVM(i)
			return
		}
	}
	t.Fatalf("VM %s not found", name)
}

// outputText returns the stripped output of the given key.
func outputText(o *Overview, key string) string {
	out := o.outputs[key]
	if out == nil {
		return ""
	}
	return ansi.Strip(strings.Join(out.lines, "\n"))
}

// drive runs a command and feeds resulting messages back into the model (ticks are skipped).
func drive(t *testing.T, o *Overview, cmd tea.Cmd) {
	t.Helper()
	for depth := 0; cmd != nil && depth < 200; depth++ {
		msg := cmd()
		switch msg := msg.(type) {
		case nil, tickMsg:
			return
		case tea.BatchMsg:
			for _, c := range msg {
				drive(t, o, c)
			}
			return
		default:
			_, cmd = o.Update(msg)
		}
	}
}

func newOverview(t *testing.T, backend *fakeBackend) *Overview {
	t.Helper()
	o := NewOverview(backend, Options{Version: "v1.2.3"})
	o.exec = backend.exec
	o.Update(tea.WindowSizeMsg{Width: 140, Height: 32})
	drive(t, o, o.scan())
	return o
}

func TestOverviewRendering(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)

	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "[1] VMs")
	assert.Contains(t, frame, " kastl v1.2.3  3 VM(s), 1 running")
	assert.Contains(t, frame, "● proj")
	assert.Regexp(t, `○ old +orphaned`, frame)
	assert.Contains(t, frame, "running (pid 4242)")
	assert.Contains(t, frame, "/work/proj")
	assert.Contains(t, frame, "review & merge")

	// Select the second VM with the keyboard and by mouse.
	o.handleKey("down")
	assert.Equal(t, 1, o.vm)
	l := o.layout()
	o.click(l.vms.x+3, l.vms.y+1)
	assert.Equal(t, 0, o.vm)
}

func TestOverviewJobStreamsOutput(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)

	selectByName(t, o, "idle")
	drive(t, o, o.handleKey("S"))
	assert.Equal(t, []string{"start idle"}, b.actions)
	out := outputText(o, "idle")
	assert.Contains(t, out, "line one")
	assert.Contains(t, out, "line two ␛[2J", "job output is sanitized")
	assert.Contains(t, out, "✓ start idle")
	assert.Empty(t, o.jobs, "job finished")

	// Failing jobs are reported.
	selectByName(t, o, "proj")
	require.Nil(t, o.handleKey("S"))
	drive(t, o, o.handleKey("y"))
	assert.Contains(t, outputText(o, "proj"), "✗ stop proj")
	assert.Contains(t, o.status, "stop proj failed")
}

func TestOverviewPush(t *testing.T) {
	tests := []struct {
		name        string
		inv         *inventory.Inventory
		wantActions []string
		wantStatus  string
	}{
		{
			name:        "VM with project",
			wantActions: []string{"push proj"},
		},
		{
			name: "VM without project",
			inv: &inventory.Inventory{VMs: []inventory.VM{
				{Name: "lost", State: inventory.StateOrphaned},
			}},
			wantStatus: "VM lost has no project folder",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := tt.inv
			if inv == nil {
				inv = newFakeInventory(t)
			}
			b := &fakeBackend{inv: inv}
			o := newOverview(t, b)

			drive(t, o, o.handleKey("p"))
			assert.Equal(t, tt.wantActions, b.actions)
			if tt.wantStatus != "" {
				assert.Equal(t, tt.wantStatus, o.status)
			} else {
				assert.Contains(t, outputText(o, "proj"), "✓ push proj")
			}
		})
	}
}

func TestOverviewFooterClick(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)

	var logs button
	for _, btn := range o.footerButtons() {
		if btn.action == actLogs {
			logs = btn
		}
	}
	require.NotZero(t, logs.x1)
	drive(t, o, o.click(logs.x0, o.height-1))
	assert.Equal(t, outputDaemonLog, o.mode)
	assert.Contains(t, ansi.Strip(o.View().Content), "Daemon log")
}

func TestOverviewReviewAndMerge(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), repo: newRepo(t)}
	o := newOverview(t, b)

	// m pulls first, then opens the review.
	drive(t, o, o.handleKey("m"))
	assert.Equal(t, []string{"fetch proj"}, b.actions)
	require.NotNil(t, o.review, "review opened after a successful pull")
	assert.Contains(t, ansi.Strip(o.View().Content), "[2] Files")

	// Review: mark the sensitive Taskfile as seen, merge, confirm.
	_, cmd := o.Update(tea.KeyPressMsg(keyFor("space")))
	drive(t, o, cmd)
	_, cmd = o.Update(tea.KeyPressMsg(keyFor("m")))
	drive(t, o, cmd)
	_, cmd = o.Update(tea.KeyPressMsg(keyFor("y")))
	drive(t, o, cmd)

	assert.Nil(t, o.review, "back in the overview")
	assert.True(t, b.merged)
	_, hasDeadline := b.mergeCtx.Deadline()
	assert.False(t, hasDeadline, "git merge and LFS are never killed halfway")
	assert.Contains(t, o.status, "merged")
}

func TestOverviewPruneNeedsConfirmation(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)

	drive(t, o, o.handleKey("x"))
	assert.Equal(t, []string{ActionDryRun}, b.actions, "preview first")
	require.True(t, o.confirmPrune)

	drive(t, o, o.handleKey("n"))
	assert.False(t, o.confirmPrune)
	assert.Equal(t, []string{ActionDryRun}, b.actions, "cancel does not prune")

	drive(t, o, o.handleKey("x"))
	drive(t, o, o.handleKey("y"))
	assert.Equal(t, []string{ActionDryRun, ActionDryRun, ActionPrune}, b.actions)
}

func TestOverviewRenderDoesNotModifyOutput(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	drive(t, o, o.handleKey("f"))

	before := append([]string(nil), o.outputs["proj"].lines...)
	for i := 0; i < 5; i++ {
		o.View()
	}
	assert.Equal(t, before, o.outputs["proj"].lines, "rendering must not change the stored output")

	o.mode = outputDaemonLog
	o.logLines = []string{"log line"}
	for i := 0; i < 5; i++ {
		o.View()
	}
	assert.Equal(t, []string{"log line"}, o.logLines)
}

func TestOverviewResources(t *testing.T) {
	inv := newFakeInventory(t)
	t0 := time.Now()
	inv.VMs[0].Resources = inventory.Resources{CPUs: 4, MemoryBytes: 8 << 30, RSSBytes: 2 << 30, CPUTicks: 1000, SampledAt: t0}
	b := &fakeBackend{inv: inv}
	o := newOverview(t, b)

	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "4 vCPU")
	assert.Contains(t, frame, "8.0 GiB · ▕██░░░░░░░░▏ 2.0 GiB used")

	// Second scan 2 s later with 200 more ticks: 1 of 4 vCPUs busy = 25%.
	next := *inv
	next.VMs = append([]inventory.VM(nil), inv.VMs...)
	next.VMs[0].Resources.CPUTicks, next.VMs[0].Resources.SampledAt = 1200, t0.Add(2*time.Second)
	o.Update(scanMsg{inv: &next})
	assert.Contains(t, ansi.Strip(o.View().Content), "25%")
}

func TestOverviewFooterDependsOnVMState(t *testing.T) {
	tests := []struct {
		name    string
		vm      string
		want    []string
		notWant []string
	}{
		{
			name:    "running VM",
			vm:      "proj",
			want:    []string{"S stop", "R restart", "s shell", "z zed", "p push", "f fetch", "m review & merge", "c config"},
			notWant: []string{"S start", "b build", "D destroy"},
		},
		{
			name:    "stopped VM",
			vm:      "idle",
			want:    []string{"S start", "b build", "m review (last fetch)", "c config", "D destroy"},
			notWant: []string{"S stop", "s shell", "p push"},
		},
		{
			name:    "orphaned VM",
			vm:      "old",
			want:    []string{"D destroy", "x prune"},
			notWant: []string{"S start", "m review", "c config"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
			selectByName(t, o, tt.vm)
			footer := ansi.Strip(o.viewFooter())
			for _, want := range tt.want {
				assert.Contains(t, footer, want)
			}
			for _, notWant := range tt.notWant {
				assert.NotContains(t, footer, notWant)
			}
		})
	}
}

func TestOverviewRefusesUnavailableActions(t *testing.T) {
	tests := []struct {
		name       string
		vm         string
		key        string
		wantStatus string
	}{
		{name: "build running VM", vm: "proj", key: "b", wantStatus: "VM proj is running"},
		{name: "push stopped VM", vm: "idle", key: "p", wantStatus: "VM idle is not running"},
		{name: "shell stopped VM", vm: "idle", key: "s", wantStatus: "VM idle is not running"},
		{name: "start orphaned VM", vm: "old", key: "S", wantStatus: "VM old is orphaned – D destroys it, x prunes all orphaned VMs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &fakeBackend{inv: newFakeInventory(t)}
			o := newOverview(t, b)
			selectByName(t, o, tt.vm)
			drive(t, o, o.handleKey(tt.key))
			assert.Empty(t, b.actions)
			assert.Equal(t, tt.wantStatus, o.status)
		})
	}
}

func TestOverviewJobsRunPerVM(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)

	// Start jobs without finishing them: one per VM runs concurrently.
	selectByName(t, o, "proj")
	fetch := o.handleKey("f")
	require.NotNil(t, fetch)
	selectByName(t, o, "idle")
	start := o.handleKey("S")
	require.NotNil(t, start)
	assert.Len(t, o.jobs, 2)
	assert.Equal(t, []string{"fetch proj", "start idle"}, b.actions)

	// A second job for the same VM is refused, and its actions leave the key bar.
	assert.Nil(t, o.handleKey("S"))
	assert.Equal(t, "wait for start idle to finish (a: cancel it)", o.status)
	assert.NotContains(t, ansi.Strip(o.viewFooter()), "S start")

	o.status = "" // A fresh status message takes precedence over the job list.
	frame := ansi.Strip(o.View().Content)
	assert.Regexp(t, `● proj +⟳ fetching…`, frame)
	assert.Regexp(t, `○ idle +⟳ starting…`, frame)
	assert.Contains(t, frame, "fetch proj, start idle …")

	// Each VM has its own output; panel [3] shows the selected one.
	drive(t, o, start)
	drive(t, o, fetch)
	assert.Empty(t, o.jobs)
	assert.Contains(t, outputText(o, "idle"), "✓ start idle")
	assert.NotContains(t, outputText(o, "idle"), "fetch proj")
	frame = ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "[3] Output · idle")
	assert.Contains(t, frame, "✓ start idle")
	assert.NotContains(t, frame, "✓ fetch proj")
}

func TestOverviewGitAndWarnings(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {
			Branch: "main", Incoming: 3, Outgoing: 1, SSHPort: 2201, Forwards: []int{8080},
			Since: time.Now().Add(-2*time.Hour - 5*time.Minute), Warnings: []string{"mount /data failed\x1b[2J"},
		},
		"idle": {Branch: "dev", Incoming: -1, Outgoing: -1},
	}}
	o := newOverview(t, b)

	frame := ansi.Strip(o.View().Content)
	assert.Regexp(t, `● proj +↓3 ↑1 ⚠`, frame)
	assert.Contains(t, frame, "up 2h05m")
	assert.Contains(t, frame, "main · ↓3 to review (m) · ↑1 to push (p)")
	assert.Contains(t, frame, "127.0.0.1:2201 · kastl shell proj")
	assert.Contains(t, frame, "127.0.0.1:8080")
	assert.Contains(t, frame, "⚠ mount /data failed␛[2J", "guest warnings are sanitized")

	selectByName(t, o, "idle")
	assert.Contains(t, ansi.Strip(o.View().Content), "dev · not fetched yet")
}

func TestOverviewRemindsOfWorkLeftInVM(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {
			Branch: "main", Incoming: 2, Outgoing: 0, Dirty: 4,
			Unfetched: []string{"a", "b", "c", "main\x1b[2J"},
		},
		"idle": {Branch: "main", Incoming: 0, Outgoing: 0, Dirty: -1},
	}}
	o := newOverview(t, b)

	frame := ansi.Strip(o.View().Content)
	assert.Regexp(t, `● proj +✎ ↓\? ↓2`, frame)
	assert.Contains(t, frame, "main · ✎ 4 uncommitted in VM · ↓? not fetched: a, b, c +1 (f) · ↓2 to review (m)")

	// The stop question and the output of the stop remind of all three.
	require.Nil(t, o.handleKey("S"))
	question := ansi.Strip(o.View().Content)
	assert.Contains(t, question, "Stop proj?")
	assert.Contains(t, question, "⚠ ✎ 4 uncommitted file(s) in the VM repository")
	drive(t, o, o.handleKey("y"))
	out := outputText(o, "proj")
	assert.Contains(t, out, "⚠ ✎ 4 uncommitted file(s) in the VM repository")
	assert.Contains(t, out, "⚠ ↓? VM commits not fetched yet on a, b, c +1 (f fetch)")
	assert.Contains(t, out, "⚠ ↓2 fetched VM commit(s) on main not merged yet (m review & merge)")

	// Nothing left in the VM: no reminders, and the state is in sync.
	selectByName(t, o, "idle")
	assert.Contains(t, ansi.Strip(o.View().Content), "main · in sync")
	assert.Empty(t, o.syncNotes(o.infos["idle"]))
}

func TestOverviewShowsBranchNotInVM(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		// A stale vm/<branch> count is not shown for a branch the VM lacks.
		"proj": {Branch: "feature", Incoming: -1, Outgoing: 2, Dirty: 0, NotInVM: true},
		"idle": {Branch: "main", Incoming: 0, Outgoing: 1, Dirty: -1},
	}}
	o := newOverview(t, b)

	frame := ansi.Strip(o.View().Content)
	assert.Regexp(t, `● proj +↑new`, frame)
	assert.NotContains(t, frame, "↑2")
	assert.Contains(t, frame, "feature · ↑ branch not in VM, push (p)")
	assert.NotContains(t, frame, "not fetched yet")

	selectByName(t, o, "idle")
	assert.Contains(t, ansi.Strip(o.View().Content), "main · ↑1 to push (p)")
}

func TestOverviewShowsTagsNotInVM(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Incoming: 0, Outgoing: 0, Dirty: 0, TagsNotInVM: []string{"v1.0.0", "v1.0.1"}},
		"idle": {Branch: "main", Incoming: 0, Outgoing: 0, Dirty: 0},
	}}
	o := newOverview(t, b)

	frame := ansi.Strip(o.View().Content)
	assert.Regexp(t, `● proj +↑tag`, frame)
	assert.Contains(t, frame, "main · ↑ tag(s) not in VM: v1.0.0, v1.0.1 (p)")
	assert.NotContains(t, frame, "in sync")

	selectByName(t, o, "idle")
	frame = ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "main · in sync")
	assert.Regexp(t, `○ idle +│`, frame, "no badge without tags to push")
}

func TestOverviewShowsTagsDifferInVM(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Incoming: 0, Outgoing: 0, Dirty: 0, TagsDiffer: []string{"v1"}},
	}}
	o := newOverview(t, b)

	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "main · ⚠ tag(s) differ in VM: v1 (git tag -d there, then p)")
	assert.NotContains(t, frame, "↑tag", "a push cannot resolve it")
	assert.NotContains(t, frame, "in sync")
}
func TestBranchListSanitizes(t *testing.T) {
	assert.Equal(t, "main␛[2J", branchList([]string{"main\x1b[2J"}))
	assert.Equal(t, "a, b", branchList([]string{"a", "b"}))
}

func TestOverviewDestroyWarnsOfUncommittedChanges(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"idle": {Branch: "main", Dirty: 3},
	}}
	o := newOverview(t, b)
	selectByName(t, o, "idle")

	drive(t, o, o.handleKey("D"))
	assert.Contains(t, ansi.Strip(o.View().Content), "⚠ ✎ 3 uncommitted file(s) in the VM repository will be lost")
}

func TestOverviewShowsOverride(t *testing.T) {
	inv := newFakeInventory(t)
	inv.VMs[0].Override = []string{"cpus 8", "memory 16G"}
	inv.VMs[0].OverridePath = "/cfg/kastl/vms/proj.yaml"
	inv.VMs[2].OverrideErr = errors.New("bad override")
	inv.VMs[2].OverridePath = "/cfg/kastl/vms/idle.yaml"
	o := newOverview(t, &fakeBackend{inv: inv})

	frame := ansi.Strip(o.View().Content)
	assert.Regexp(t, `● proj +⚙`, frame)
	assert.Regexp(t, `○ idle +⚙!`, frame)
	assert.Contains(t, frame, "Override  cpus 8 · memory 16G")
	assert.Contains(t, frame, "/cfg/kastl/vms/proj.yaml")

	selectByName(t, o, "idle")
	frame = ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "Override  INVALID – fix with 'kastl config edit'")
	assert.Contains(t, frame, "/cfg/kastl/vms/idle.yaml")

	selectByName(t, o, "old")
	assert.NotContains(t, ansi.Strip(o.View().Content), "Override ", "no override, no line")
}

func TestOverviewConfigAction(t *testing.T) {
	for _, vm := range []string{"proj", "idle"} {
		t.Run(vm, func(t *testing.T) {
			b := &fakeBackend{inv: newFakeInventory(t)}
			o := newOverview(t, b)
			selectByName(t, o, vm)
			assert.NotNil(t, o.handleKey("c"), "the editor runs in the foreground")
			assert.Equal(t, []string{"config " + vm}, b.actions)
		})
	}

	o := newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	o.Update(execDoneMsg{action: ActionConfig})
	assert.Contains(t, o.status, "local override saved")
	o.Update(execDoneMsg{action: ActionConfig, err: errors.New("exit status 1")})
	assert.Contains(t, o.status, "local override is invalid")
}

func TestOverviewShowsPendingRestart(t *testing.T) {
	inv := newFakeInventory(t)
	inv.VMs[0].Resources = inventory.Resources{CPUs: 2, MemoryBytes: 4 << 30, ConfiguredCPUs: 8, ConfiguredMemoryBytes: 4 << 30}
	o := newOverview(t, &fakeBackend{inv: inv})

	frame := ansi.Strip(o.View().Content)
	assert.Regexp(t, `● proj +↻`, frame)
	assert.Contains(t, frame, "Pending   cpus 2 → 8 · restart (R) to apply")
}

func TestTildePath(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	assert.Equal(t, "~/.config/kastl/vms/a.yaml", tildePath("/home/me/.config/kastl/vms/a.yaml"))
	assert.Equal(t, "/home/meow/x", tildePath("/home/meow/x"), "only whole path components")
	assert.Equal(t, "/etc/x", tildePath("/etc/x"))
}

func TestOverviewDestroyNeedsTypedName(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	selectByName(t, o, "idle")

	drive(t, o, o.handleKey("D"))
	require.NotNil(t, o.destroy)
	assert.Contains(t, ansi.Strip(o.View().Content), "Type the VM name to confirm")

	// A wrong name keeps the dialog open; keys are typed into it, not run as actions.
	for _, key := range []string{"i", "d", "x", "backspace", "enter"} {
		drive(t, o, o.handleKey(key))
	}
	require.NotNil(t, o.destroy)
	assert.Equal(t, "id", o.destroy.typed)
	assert.Equal(t, "type idle to confirm", o.status)
	assert.Empty(t, b.actions)

	// Esc cancels.
	drive(t, o, o.handleKey("esc"))
	assert.Nil(t, o.destroy)
	assert.Empty(t, b.actions)

	// The right name destroys.
	drive(t, o, o.handleKey("D"))
	for _, key := range []string{"i", "d", "l", "e", "enter"} {
		drive(t, o, o.handleKey(key))
	}
	assert.Nil(t, o.destroy)
	assert.Equal(t, []string{"destroy idle"}, b.actions)
}

func TestOverviewBuild(t *testing.T) {
	tests := []struct {
		name        string
		keys        []string
		wantActions []string
		wantStatus  string
	}{
		{name: "plain build", keys: []string{"enter"}, wantActions: []string{"build idle"}},
		{name: "all options", keys: []string{"c", "u", "enter"}, wantActions: []string{"build idle --no-cache --pull"}},
		{name: "toggle twice", keys: []string{"c", "c", "enter"}, wantActions: []string{"build idle"}},
		{name: "cancel", keys: []string{"c", "esc"}, wantStatus: "build cancelled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &fakeBackend{inv: newFakeInventory(t)}
			o := newOverview(t, b)
			selectByName(t, o, "idle")

			drive(t, o, o.handleKey("b"))
			require.NotNil(t, o.build)
			assert.Contains(t, ansi.Strip(o.View().Content), "build without cache")
			for _, key := range tt.keys {
				drive(t, o, o.handleKey(key))
			}
			assert.Nil(t, o.build)
			assert.Equal(t, tt.wantActions, b.actions)
			if tt.wantStatus != "" {
				assert.Equal(t, tt.wantStatus, o.status)
			} else {
				assert.Contains(t, outputText(o, "idle"), "✓ "+tt.wantActions[0])
			}
		})
	}

	// Running VMs are not rebuilt from the TUI.
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	drive(t, o, o.handleKey("b"))
	assert.Nil(t, o.build)
	assert.Equal(t, "VM proj is running", o.status)
}

func TestOverviewDestroyAndStartFresh(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"idle": {Branch: "main", Incoming: 2, Outgoing: 0},
	}}
	o := newOverview(t, b)
	selectByName(t, o, "idle")

	drive(t, o, o.handleKey("D"))
	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "⚠ ↓2 unmerged VM commit(s) on main will be backed up")
	assert.Contains(t, frame, "[ ] start a fresh VM afterwards")

	// Tab toggles the option; letters still go into the name.
	for _, key := range []string{"tab", "i", "d", "l", "e"} {
		drive(t, o, o.handleKey(key))
	}
	require.NotNil(t, o.destroy)
	assert.True(t, o.destroy.recreate)
	assert.Equal(t, "idle", o.destroy.typed)
	assert.Contains(t, ansi.Strip(o.View().Content), "Destroy & start fresh")

	drive(t, o, o.handleKey("enter"))
	assert.Equal(t, []string{"recreate idle"}, b.actions)
	assert.Contains(t, outputText(o, "idle"), "✓ recreate idle")
}

func TestOverviewGrowDataDisk(t *testing.T) {
	const from, to = int64(1 << 30), int64(10 << 30)
	tests := []struct {
		name, vm, key string
		answers       []string // Keys for the restart dialog before the data disk question.
		keys          []string
		wantActions   []string
		wantStatus    string
	}{
		{name: "grow", vm: "idle", key: "S", keys: []string{"y"}, wantActions: []string{fmt.Sprintf("start idle --grow-data-disk %d", to)}},
		{name: "keep size", vm: "idle", key: "S", keys: []string{"n"}, wantActions: []string{"start idle --keep-data-disk"}},
		{name: "cancel", vm: "idle", key: "S", keys: []string{"esc"}, wantStatus: "start cancelled"},
		{name: "restart grows", vm: "proj", key: "R", answers: []string{"enter"}, keys: []string{"y"}, wantActions: []string{fmt.Sprintf("restart proj --grow-data-disk %d", to)}},
		{name: "restart keeps size", vm: "proj", key: "R", answers: []string{"enter"}, keys: []string{"n"}, wantActions: []string{"restart proj --keep-data-disk"}},
		{name: "restart with rebuild", vm: "proj", key: "R", answers: []string{"b", "enter"}, keys: []string{"y"},
			wantActions: []string{fmt.Sprintf("restart proj --rebuild --grow-data-disk %d", to)}},
		{name: "restart cancelled at the disk", vm: "proj", key: "R", answers: []string{"enter"}, keys: []string{"esc"}, wantStatus: "restart cancelled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := newFakeInventory(t)
			for i := range inv.VMs {
				inv.VMs[i].Resources.DataDiskGrowFrom, inv.VMs[i].Resources.DataDiskGrowTo = from, to
			}
			b := &fakeBackend{inv: inv}
			o := newOverview(t, b)
			selectByName(t, o, tt.vm)

			drive(t, o, o.handleKey(tt.key))
			for _, key := range tt.answers {
				drive(t, o, o.handleKey(key))
			}
			require.NotNil(t, o.grow)
			frame := ansi.Strip(o.View().Content)
			assert.Contains(t, frame, "asks for 10.0 GiB, the data disk has 1.0 GiB")
			assert.Empty(t, b.actions, "nothing runs before the answer")
			for _, key := range tt.keys {
				drive(t, o, o.handleKey(key))
			}
			assert.Nil(t, o.grow)
			assert.Equal(t, tt.wantActions, b.actions)
			if tt.wantStatus != "" {
				assert.Equal(t, tt.wantStatus, o.status)
			}
		})
	}

	// Without a larger vm.dataDisk nothing is asked.
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	selectByName(t, o, "idle")
	drive(t, o, o.handleKey("S"))
	assert.Nil(t, o.grow)
	assert.Equal(t, []string{"start idle"}, b.actions)
}

func TestOverviewRestart(t *testing.T) {
	tests := []struct {
		name        string
		keys        []string
		wantActions []string
		wantStatus  string
		wantOpen    bool
	}{
		{name: "enter", keys: []string{"enter"}, wantActions: []string{"restart proj"}},
		{name: "y", keys: []string{"y"}, wantActions: []string{"restart proj"}},
		{name: "rebuild", keys: []string{"b", "enter"}, wantActions: []string{"restart proj --rebuild"}},
		{name: "rebuild toggled off", keys: []string{"b", "b", "enter"}, wantActions: []string{"restart proj"}},
		{name: "esc", keys: []string{"b", "esc"}, wantStatus: "restart cancelled"},
		{name: "n", keys: []string{"n"}, wantStatus: "restart cancelled"},
		{name: "other key", keys: []string{"R", "s"}, wantOpen: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &fakeBackend{inv: newFakeInventory(t)}
			o := newOverview(t, b)
			selectByName(t, o, "proj")

			require.Nil(t, o.handleKey("R"))
			require.NotNil(t, o.restart)
			frame := ansi.Strip(o.View().Content)
			assert.Contains(t, frame, "Restart proj?")
			assert.Contains(t, frame, "[ ] rebuild the root disk")
			assert.Empty(t, b.actions, "nothing runs before the answer")

			for _, key := range tt.keys {
				drive(t, o, o.handleKey(key))
			}
			assert.Equal(t, tt.wantActions, b.actions)
			assert.Equal(t, tt.wantOpen, o.restart != nil)
			if tt.wantStatus != "" {
				assert.Equal(t, tt.wantStatus, o.status)
			}
		})
	}

	// The rebuild choice shows in the dialog and in the job name.
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	o.handleKey("R")
	o.handleKey("b")
	assert.Contains(t, ansi.Strip(o.View().Content), "[x] rebuild the root disk")
	drive(t, o, o.handleKey("enter"))
	assert.Contains(t, outputText(o, "proj"), "restart proj --rebuild")
}

func TestOverviewRestartQuestionForVMStoppedMeanwhile(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	require.Nil(t, o.handleKey("R"))

	o.restart.vm = "idle" // Stopped meanwhile: restart is no action of it.
	assert.Nil(t, o.handleKey("enter"))
	assert.Empty(t, b.actions)
	assert.Equal(t, "VM idle is not running now – restart cancelled", o.status)
}

func TestOverviewReviewOfStoppedVMSkipsFetch(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), repo: newRepo(t)}
	o := newOverview(t, b)
	selectByName(t, o, "idle")

	drive(t, o, o.handleKey("m"))
	assert.Empty(t, b.actions, "no fetch from a stopped VM")
	require.NotNil(t, o.review)
}

func TestOverviewStatusExpires(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	now := time.Now()
	o.now = func() time.Time { return now }

	o.handleKey("b")
	require.Equal(t, "VM proj is running", o.status)

	o.Update(tickMsg{})
	assert.NotEmpty(t, o.status, "still fresh")
	now = now.Add(statusTTL)
	o.Update(tickMsg{})
	assert.Empty(t, o.status, "expired")
}

func TestHumanDuration(t *testing.T) {
	tests := []struct {
		in   time.Duration
		want string
	}{
		{in: -time.Second, want: "0s"},
		{in: 45 * time.Second, want: "45s"},
		{in: 12 * time.Minute, want: "12m"},
		{in: 3*time.Hour + 5*time.Minute, want: "3h05m"},
		{in: 52 * time.Hour, want: "2d 4h"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, humanDuration(tt.in))
	}
}

func TestUsageBar(t *testing.T) {
	assert.Equal(t, "▕░░░░▏", usageBar(0, 4))
	assert.Equal(t, "▕██░░▏", usageBar(50, 4))
	assert.Equal(t, "▕████▏", usageBar(150, 4))
}

// collectJob reads all messages of a streaming job until its jobDoneMsg.
func collectJob(t *testing.T, ch chan tea.Msg) ([]string, error) {
	t.Helper()
	var lines []string
	timeout := time.After(10 * time.Second)
	for {
		select {
		case msg := <-ch:
			switch msg := msg.(type) {
			case jobLineMsg:
				lines = append(lines, msg.line)
			case jobDoneMsg:
				return lines, msg.err
			}
		case <-timeout:
			t.Fatal("job did not finish")
		}
	}
}

func TestRunStreaming(t *testing.T) {
	tests := []struct {
		name      string
		script    string
		wantLines int
		firstLine string
		lastLine  string
		wantErr   bool
	}{
		{
			name:      "all lines before done",
			script:    "i=1; while [ $i -le 500 ]; do echo line $i; i=$((i+1)); done",
			wantLines: 500,
			firstLine: "line 1",
			lastLine:  "line 500",
		},
		{
			name:      "overlong line is cut, later output is shown",
			script:    "head -c 2000000 /dev/zero | tr '\\0' x; echo; printf 'a\\r\\nlast'; exit 4",
			wantLines: 3,
			firstLine: strings.Repeat("x", maxJobLineBytes) + lineCutNote,
			lastLine:  "last",
			wantErr:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ch, err := runStreaming(exec.Command("sh", "-c", tt.script), nil)
			require.NoError(t, err)

			lines, err := collectJob(t, ch)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			if tt.wantLines > 0 {
				require.Len(t, lines, tt.wantLines)
				assert.Equal(t, tt.firstLine, lines[0])
			}
			require.NotEmpty(t, lines)
			assert.Equal(t, tt.lastLine, lines[len(lines)-1])

			select {
			case msg := <-ch:
				t.Fatalf("unexpected message after jobDoneMsg: %#v", msg)
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}

// countingBackend counts scans.
type countingBackend struct {
	fakeBackend
	scans int
}

func (s *countingBackend) Scan(ctx context.Context) (*inventory.Inventory, error) {
	s.scans++
	return s.fakeBackend.Scan(ctx)
}

func TestOverviewScansDoNotOverlap(t *testing.T) {
	b := &countingBackend{fakeBackend: fakeBackend{inv: newFakeInventory(t)}}
	o := NewOverview(b, Options{Version: "v1.2.3"})
	o.Update(tea.WindowSizeMsg{Width: 140, Height: 32})

	first := o.scan()
	require.NotNil(t, first)
	assert.Nil(t, o.scanIfIdle(), "the periodic refresh skips while a scan runs")
	assert.Nil(t, o.scan(), "an explicit scan is queued while one runs")

	// The inventory arrives; the scan runs on until the last VM info.
	_, infos := o.Update(first())
	require.NotNil(t, infos)
	assert.Nil(t, o.scanIfIdle(), "still scanning while infos are pending")
	next := applyInfos(t, o, infos)
	require.NotNil(t, next, "queued scan starts after the last info of the first one")
	assert.Nil(t, o.scanIfIdle())

	_, infos = o.Update(next())
	assert.Nil(t, applyInfos(t, o, infos), "nothing queued")
	assert.Equal(t, 2, b.scans)
	assert.NotNil(t, o.scanIfIdle(), "idle again")
}

// applyInfos runs the info commands of a scan one after another and returns the command
// the last one led to (the queued scan, if any).
func applyInfos(t *testing.T, o *Overview, cmd tea.Cmd) tea.Cmd {
	t.Helper()
	batch, ok := cmd().(tea.BatchMsg)
	require.True(t, ok, "infos come as a batch")
	var last tea.Cmd
	for _, c := range batch {
		_, last = o.Update(c())
	}
	return last
}

// blockingBackend holds the info of one VM until release is closed.
type blockingBackend struct {
	fakeBackend
	slow    string
	release chan struct{}
}

func (s *blockingBackend) Info(ctx context.Context, vm inventory.VM, selected bool) VMInfo {
	if vm.Name == s.slow {
		<-s.release
	}
	return s.fakeBackend.Info(ctx, vm, selected)
}

func TestOverviewShowsListBeforeInfos(t *testing.T) {
	b := &blockingBackend{fakeBackend: fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Upstream: "origin/main", Unpushed: 2, PushRemote: "origin", Incoming: -1, Outgoing: -1, Dirty: -1, HostDirty: -1, Behind: -1},
		"idle": {Branch: "feature", Unpushed: 3, PushRemote: "origin", Incoming: -1, Outgoing: -1, Dirty: -1, HostDirty: -1, Behind: -1},
	}}, slow: "proj", release: make(chan struct{})}
	o := NewOverview(b, Options{Version: "v1.2.3"})
	o.Update(tea.WindowSizeMsg{Width: 140, Height: 32})

	_, infos := o.Update(o.scan()())
	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "● proj", "the list shows before any info")
	assert.Contains(t, frame, "idle")
	assert.NotContains(t, frame, "⇡", "no details yet")

	// The slow VM delays only its own details.
	batch, ok := infos().(tea.BatchMsg)
	require.True(t, ok)
	results := make(chan tea.Msg, len(batch))
	for _, c := range batch {
		go func() { results <- c() }()
	}
	o.Update(<-results) // idle or old: not blocked
	o.Update(<-results)
	frame = ansi.Strip(o.View().Content)
	assert.Regexp(t, `idle +⇡new`, frame)
	assert.NotContains(t, frame, "⇡2", "proj still waits")
	assert.True(t, o.scanning, "the scan runs until the slow VM answers")

	close(b.release)
	_, cmd := o.Update(<-results)
	assert.Nil(t, cmd)
	assert.False(t, o.scanning)
	assert.Regexp(t, `● proj +⇡2`, ansi.Strip(o.View().Content))

	// A rescan keeps the details shown until the new ones arrive, except for a VM whose
	// name now belongs to another project.
	next := *b.inv
	next.VMs = append([]inventory.VM(nil), b.inv.VMs...)
	i := slices.IndexFunc(next.VMs, func(vm inventory.VM) bool { return vm.Name == "idle" })
	next.VMs[i].Workspace = "/work/other"
	o.scanning = true
	o.Update(scanMsg{inv: &next})
	assert.Contains(t, o.infos, "proj")
	assert.NotContains(t, o.infos, "idle", "the name belongs to another project now")
}

func TestOverviewShowsUnpushedCommits(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Incoming: 0, Outgoing: 0, Dirty: 0, Upstream: "origin/main", PushRemote: "origin", Unpushed: 2, Behind: 1},
		"idle": {Branch: "feature", Incoming: -1, Outgoing: -1, Dirty: -1, PushRemote: "origin", Unpushed: 3},
	}}
	o := newOverview(t, b)

	frame := ansi.Strip(o.View().Content)
	assert.Regexp(t, `● proj +⇡2`, frame)
	assert.Regexp(t, `idle +⇡new`, frame)
	assert.Contains(t, frame, "Upstream  origin/main · ⇡2 not pushed, git push (P) · 1 behind")
	assert.Contains(t, frame, "P git push")

	// A stopped VM shows it as well: the host repository does not need the VM.
	selectByName(t, o, "idle")
	frame = ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "Upstream  origin · ⇡ branch not pushed yet, git push (P)")
	assert.Contains(t, frame, "P git push")
}

func TestOverviewHidesGitPushWhenPushed(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Incoming: 0, Outgoing: 0, Dirty: 0, Upstream: "origin/main", PushRemote: "origin"},
		"idle": {Branch: "main", Incoming: 0, Outgoing: 0, Dirty: -1, Unpushed: -1, Behind: -1},
	}}
	o := newOverview(t, b)

	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "Upstream  origin/main · pushed")
	assert.NotContains(t, frame, "⇡")
	assert.NotContains(t, frame, "git push")

	drive(t, o, o.handleKey("P"))
	assert.Nil(t, o.gitPush)
	assert.Contains(t, o.status, "nothing to push: main is pushed to origin/main")

	// Without upstream and origin remote there is nothing to push to.
	selectByName(t, o, "idle")
	assert.Contains(t, ansi.Strip(o.View().Content), "Upstream  -")
	drive(t, o, o.handleKey("P"))
	assert.Nil(t, o.gitPush)
	assert.Contains(t, o.status, "main has no upstream and the project has no origin remote")
	assert.Empty(t, b.actions)
}

func TestOverviewGitPushNeedsConfirmation(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Head: "abc", Incoming: 0, Outgoing: 0, Dirty: 0, Upstream: "origin/main", PushRemote: "origin", Unpushed: 2, Behind: 1},
		"old":  {Branch: "feature", Upstream: "origin/main", PushRemote: "origin", Unpushed: 1, Incoming: -1, Outgoing: -1, Dirty: -1},
		"idle": {Branch: "feature", Incoming: -1, Outgoing: -1, Dirty: -1, PushRemote: "origin", Unpushed: 1},
	}}
	o := newOverview(t, b)

	drive(t, o, o.handleKey("P"))
	require.NotNil(t, o.gitPush)
	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "Push main to origin/main:")
	assert.Contains(t, frame, "git push origin main")
	assert.Contains(t, frame, "2 commit(s) not pushed yet.")
	assert.Contains(t, frame, "⚠ origin/main has 1 commit(s) not in main: the push may be rejected, pull first")

	drive(t, o, o.handleKey("n"))
	assert.Nil(t, o.gitPush)
	assert.Empty(t, b.actions, "cancel does not push")

	drive(t, o, o.handleKey("P"))
	drive(t, o, o.handleKey("y"))
	assert.Nil(t, o.gitPush)
	assert.Equal(t, []string{ActionGitPush + " proj"}, b.actions)
	out := outputText(o, "proj")
	assert.Contains(t, out, "$ sh -c")
	assert.Contains(t, out, "pushed\n✓ git push proj", "the output on the terminal is kept for [3]")
	assert.Equal(t, "$ sh -c echo pushed\npushed\n", b.terminal.String(), "runs on the terminal, so it can prompt")
	assert.Empty(t, o.jobs, "no background job without a terminal")

	// A branch without upstream is pushed with --set-upstream, also for a stopped VM.
	selectByName(t, o, "idle")
	drive(t, o, o.handleKey("P"))
	require.NotNil(t, o.gitPush)
	assert.Contains(t, ansi.Strip(o.View().Content), "git push --set-upstream origin feature")
	drive(t, o, o.handleKey("enter"))
	assert.Equal(t, []string{ActionGitPush + " proj", ActionGitPush + " idle"}, b.actions)
	assert.Equal(t, []GitPush{
		{Branch: "main", Remote: "origin", Upstream: "origin/main", Head: "abc"},
		{Branch: "feature", Remote: "origin"},
	}, b.pushes, "the backend pushes what the dialog showed")
}

func TestOverviewShowsBackups(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Incoming: 0, Outgoing: 0, Dirty: 0, Backups: 3, BackupsUnique: 2},
		"idle": {Branch: "main", Incoming: -1, Outgoing: -1, Dirty: -1, Backups: 1},
	}}
	o := newOverview(t, b)

	frame := ansi.Strip(o.View().Content)
	assert.Regexp(t, `● proj +⟲2`, frame)
	assert.NotContains(t, frame, "⟲1", "redundant backups get no badge")
	assert.Contains(t, frame, "Backups   3 · ⟲ 2 with commits on no branch · kastl backups")

	selectByName(t, o, "idle")
	assert.Contains(t, ansi.Strip(o.View().Content), "Backups   1 · all on a branch, redundant · kastl backups")
}

func TestOverviewHidesBackupsWithoutAny(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Incoming: 0, Outgoing: 0, Dirty: 0},
	}}
	o := newOverview(t, b)
	frame := ansi.Strip(o.View().Content)
	assert.NotContains(t, frame, "Backups")
	assert.NotContains(t, frame, "⟲")
}

func TestOverviewDetailsCommitsMountsForwards(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {
			Branch: "main", Incoming: 7, Outgoing: -1,
			NewCommits: []string{"abc1234 newest \x1b[2Jcommit", "def5678 older"},
			Mounts: []MountInfo{
				{Source: "bin", Target: "~/src/proj/bin", ReadOnly: false},
				{Source: "data", Target: "/srv/data\x1b]52;c;x\x07", ReadOnly: true},
			},
			Forwards: []int{8080},
		},
		"idle": {Branch: "dev", Incoming: -1, Outgoing: -1, Forwards: []int{3000, 3001}},
	}}
	o := newOverview(t, b)

	selectByName(t, o, "proj")
	frame := o.View().Content
	assert.NotContains(t, frame, "\x1b[2J")
	assert.NotContains(t, frame, "\x1b]52")
	plain := ansi.Strip(frame)
	assert.Contains(t, plain, "main · ↓7 to review (m)")
	assert.Regexp(t, `↓ abc1234 newest .*commit`, plain)
	assert.Contains(t, plain, "↓ def5678 older")
	assert.Contains(t, plain, "… 5 more, review with m")
	assert.Contains(t, plain, "Mounts    bin → ~/src/proj/bin (rw)")
	assert.Regexp(t, `data → /srv/data.* \(ro\)`, plain)
	assert.Contains(t, plain, "Forwards  127.0.0.1:8080")
	assert.NotContains(t, plain, "on start")
	// [2] grows with its content, so nothing is cut off.
	assert.Contains(t, plain, "Upstream")
	assert.Greater(t, o.layout().details.h, len(o.detailLines()))

	// A stopped VM shows the configured forwards.
	selectByName(t, o, "idle")
	plain = ansi.Strip(o.View().Content)
	assert.Contains(t, plain, "Forwards  127.0.0.1:3000-3001 · on start")
	assert.NotContains(t, plain, "Mounts")
}

func TestOverviewDetailsLeaveRoomForOutput(t *testing.T) {
	commits := make([]string, MaxNewCommits)
	for i := range commits {
		commits[i] = "abc1234 commit"
	}
	mounts := make([]MountInfo, 20)
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Incoming: 9, NewCommits: commits, Mounts: mounts},
	}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")

	l := o.layout()
	bodyH := o.height - 2
	assert.Equal(t, bodyH, l.details.h+l.output.h)
	assert.GreaterOrEqual(t, l.output.h, bodyH/3)
}

func TestOverviewDestroyWithoutProject(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	selectByName(t, o, "old")

	drive(t, o, o.handleKey("D"))
	require.NotNil(t, o.destroy)
	assert.True(t, o.destroy.withoutProject)
	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "VM commits cannot be backed up")
	assert.NotContains(t, frame, "start a fresh VM", "nothing to start without a project")

	// Tab does not toggle a fresh start.
	for _, key := range []string{"tab", "o", "l", "d"} {
		drive(t, o, o.handleKey(key))
	}
	assert.False(t, o.destroy.recreate)
	drive(t, o, o.handleKey("enter"))
	assert.Equal(t, []string{"destroy old"}, b.actions)
}

func TestOverviewUnreachableProject(t *testing.T) {
	inv := newFakeInventory(t)
	inv.VMs = append(inv.VMs, inventory.VM{
		Name: "usb", Paths: inv.VMs[0].Paths, Workspace: "/media/usb/proj",
		State: inventory.StateUnknown, Reason: "workspace not reachable (/media not mounted?)",
	})
	b := &fakeBackend{inv: inv}
	o := newOverview(t, b)
	selectByName(t, o, "usb")

	footer := ansi.Strip(o.viewFooter())
	assert.Contains(t, footer, "D destroy")
	assert.NotContains(t, footer, "S start")
	drive(t, o, o.handleKey("S"))
	assert.Equal(t, "VM usb: workspace not reachable (/media not mounted?) – D destroys it", o.status)

	// The project cannot be loaded: the dialog must not promise a backup of the commits.
	drive(t, o, o.handleKey("D"))
	require.NotNil(t, o.destroy)
	assert.True(t, o.destroy.withoutProject)
	assert.Contains(t, ansi.Strip(o.View().Content), "VM commits cannot be backed up")
}

func TestOverviewDetailsGPU(t *testing.T) {
	inv := newFakeInventory(t)
	// proj runs with a GPU that was removed from the override meanwhile; idle needs one.
	inv.VMs[0].Resources = inventory.Resources{GPUs: []string{"0000:02:00.0"}, GPUsKnown: true}
	inv.VMs[2].Resources = inventory.Resources{GPUNeeded: true}
	b := &fakeBackend{inv: inv, infos: map[string]VMInfo{
		"proj": {Branch: "main", Incoming: -1, Outgoing: -1, GPUs: []string{"0000:02:00.0 AD104 [GeForce RTX 4070 SUPER]"}},
		"idle": {Branch: "dev", Incoming: -1, Outgoing: -1},
	}}
	o := newOverview(t, b)

	selectByName(t, o, "proj")
	plain := ansi.Strip(o.View().Content)
	assert.Contains(t, plain, "GPU       0000:02:00.0 AD104 [GeForce RTX 4070 SUPER]")
	assert.Contains(t, plain, "gpus 0000:02:00.0 → none · restart (R) to apply")
	assert.Regexp(t, `proj .*GPU ↻`, plain, "badges in the list")

	selectByName(t, o, "idle")
	plain = ansi.Strip(o.View().Content)
	assert.Contains(t, plain, "GPU       automatic · a free GPU ready for passthrough on start")
	assert.Regexp(t, `idle +GPU`, plain, "badge also for an automatic GPU")

	// A stopped VM with an assigned GPU, without a description from the backend.
	o.inv.VMs[2].Resources = inventory.Resources{GPUs: []string{"0000:02:00.0"}}
	plain = ansi.Strip(o.View().Content)
	assert.Contains(t, plain, "GPU       0000:02:00.0 · on start")
}

func TestOverviewOutputWrapsLongLines(t *testing.T) {
	o := newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	selectByName(t, o, "proj")
	width := o.outputWidth()
	long := "error: push to vm: " + strings.Repeat("word ", width/5*2) + "THE-END"
	o.appendOutput("proj", "first")
	o.appendOutput("proj", long)

	plain := ansi.Strip(o.View().Content)
	assert.Contains(t, plain, "THE-END", "the end of the long line is shown, not cut off")
	assert.NotContains(t, plain, "word…")

	lines, _ := o.visibleOutput()
	require.Greater(t, len(lines), 2, "the long line takes several lines")
	for _, line := range lines {
		assert.LessOrEqual(t, ansi.StringWidth(line), width)
	}

	// Scrolling counts wrapped lines: with more lines than fit, the top is reachable and the
	// end is followed again at the bottom.
	for i := range 3 * o.outputHeight() {
		o.appendOutput("proj", fmt.Sprintf("line %d", i))
	}
	o.scrollOutput(-1000)
	_, off := o.visibleOutput()
	assert.Zero(t, off)
	o.scrollOutput(1000)
	lines, off = o.visibleOutput()
	assert.Equal(t, len(lines)-o.outputHeight(), off)
	assert.True(t, o.outputs["proj"].follow)
}

func TestOverviewDetailsGPUPickedAutomatically(t *testing.T) {
	inv := newFakeInventory(t)
	inv.VMs[0].Resources = inventory.Resources{GPUs: []string{"0000:02:00.0"}, GPUsKnown: true, GPUNeeded: true}
	o := newOverview(t, &fakeBackend{inv: inv, infos: map[string]VMInfo{
		"proj": {Branch: "main", Incoming: -1, Outgoing: -1},
	}})
	selectByName(t, o, "proj")
	plain := ansi.Strip(o.View().Content)
	assert.Contains(t, plain, "GPU       0000:02:00.0 · picked automatically")
	assert.NotContains(t, plain, "restart (R)", "an automatic GPU needs no restart")
}

func TestOverviewReleasesMouse(t *testing.T) {
	o := newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	assert.Equal(t, tea.MouseModeCellMotion, o.View().MouseMode)
	assert.Contains(t, ansi.Strip(o.View().Content), "! select text")

	assert.Nil(t, o.handleKey("!"))
	assert.Equal(t, tea.MouseModeNone, o.View().MouseMode)
	assert.Contains(t, o.status, "mouse released")
	assert.Contains(t, ansi.Strip(o.View().Content), "! mouse back")

	o.handleKey("!")
	assert.Equal(t, tea.MouseModeCellMotion, o.View().MouseMode)
	assert.Contains(t, ansi.Strip(o.View().Content), "! select text")
}

func TestOverviewCopyOutput(t *testing.T) {
	o := newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	key := o.outputKey()

	o.mode = outputJob
	delete(o.outputs, key)
	assert.Nil(t, o.handleKey("y"))
	assert.Equal(t, "[3] is empty, nothing to copy", o.status)

	o.appendOutput(key, "")
	o.appendOutput(key, lipgloss.NewStyle().Foreground(o.pal.ok).Render("✓ start proj"))
	o.appendOutput(key, "guest \x1b]52;c;aGk=\x07 line")
	assert.NotNil(t, o.handleKey("y"))
	assert.Contains(t, o.status, "copied 2 line(s)")
	text := o.outputText()
	assert.True(t, strings.HasPrefix(text, "✓ start proj\nguest "), text)
	assert.NotContains(t, text, "\x1b", "no control sequences in the clipboard")
	assert.NotContains(t, text, "\x07")

	o.mode = outputDaemonLog
	o.logLines = []string{"log line 1", "log line 2"}
	assert.Equal(t, "log line 1\nlog line 2", o.outputText())
}

func TestOverviewWithoutZed(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	o.withoutZed = true
	selectByName(t, o, "proj")

	footer := ansi.Strip(o.viewFooter())
	assert.NotContains(t, footer, "z zed", "hidden from the key bar")
	assert.Contains(t, footer, "s shell", "the other actions stay")

	drive(t, o, o.handleKey("z"))
	assert.Empty(t, b.actions, "the key does not run it either")
	assert.Equal(t, "no zed over SSH: it would open on this host, not on your computer", o.status)

	help := strings.Join(o.overviewHelp(), "\n")
	assert.NotContains(t, help, "z open in Zed")
	assert.Contains(t, help, "no Zed over SSH")
}

func TestOverviewShowsUncommittedHostChanges(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		// In sync by commits, but the host has changes that neither p nor P carries.
		"proj": {Branch: "main", Incoming: 0, Outgoing: 0, Dirty: 0, HostDirty: 2},
		"idle": {Branch: "main", Incoming: 0, Outgoing: 0, Dirty: 0, HostDirty: -1},
	}}
	o := newOverview(t, b)

	frame := ansi.Strip(o.View().Content)
	assert.Regexp(t, `● proj +✎h`, frame)
	assert.Contains(t, frame, "main · ✎h 2 uncommitted on host, commit before p")
	assert.NotContains(t, frame, "in sync")
	assert.Empty(t, o.syncNotes(o.infos["proj"]), "stopping the VM loses nothing of the host")

	// Unknown is not reported as a change.
	selectByName(t, o, "idle")
	frame = ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "main · in sync")
	assert.NotContains(t, frame, "uncommitted on host")
}

func TestOverviewAsksBeforeStop(t *testing.T) {
	tests := []struct {
		name        string
		answer      string
		wantActions []string
		wantStatus  string
	}{
		{name: "yes", answer: "y", wantActions: []string{"stop proj"}},
		{name: "enter", answer: "enter", wantActions: []string{"stop proj"}},
		{name: "no", answer: "n", wantStatus: "stop cancelled"},
		{name: "esc", answer: "esc", wantStatus: "stop cancelled"},
		{name: "other key", answer: "S"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &fakeBackend{inv: newFakeInventory(t)}
			o := newOverview(t, b)
			selectByName(t, o, "proj")

			require.Nil(t, o.handleKey("S"))
			require.NotNil(t, o.stop)
			assert.Contains(t, ansi.Strip(o.View().Content), "Stop proj?")
			assert.Empty(t, b.actions, "nothing stops before the answer")

			drive(t, o, o.handleKey(tt.answer))
			assert.Equal(t, tt.wantActions, b.actions)
			if tt.wantStatus != "" {
				assert.Equal(t, tt.wantStatus, o.status)
			}
			if tt.answer == "S" {
				assert.NotNil(t, o.stop, "other keys keep the question open")
			} else {
				assert.Nil(t, o.stop)
			}
		})
	}
}

func TestOverviewStopQuestionForVMGoneMeanwhile(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	require.Nil(t, o.handleKey("S"))

	o.stop.vm = "gone" // Destroyed meanwhile.
	assert.Nil(t, o.handleKey("y"))
	assert.Empty(t, b.actions)
	assert.Equal(t, "VM gone no longer exists", o.status)

	// The question stops its own VM, not the one selected meanwhile.
	require.Nil(t, o.handleKey("S"))
	selectByName(t, o, "idle")
	drive(t, o, o.handleKey("y"))
	assert.Equal(t, []string{"stop proj"}, b.actions)

	// A VM stopped meanwhile is not stopped again.
	selectByName(t, o, "proj")
	require.Nil(t, o.handleKey("S"))
	o.stop.vm = "idle"
	assert.Nil(t, o.handleKey("y"))
	assert.Equal(t, []string{"stop proj"}, b.actions)
	assert.Equal(t, "VM idle is not running now – stop cancelled", o.status)
}

func TestOverviewShowsOtherVMBranches(t *testing.T) {
	// The host merged and deleted dev and is on main; the VM kept working on dev.
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {
			Branch: "main", Incoming: 0, Outgoing: 0, Dirty: -1, HostDirty: -1,
			OtherBranches: []BranchCommits{
				{Branch: "dev", Commits: 2},
				{Branch: "feature", Commits: 1, OnHost: true},
				{Branch: "x\x1b[2J", Commits: 3},
			},
			OtherBranchesUnchecked: 4,
		},
	}}
	o := newOverview(t, b)

	frame := ansi.Strip(o.View().Content)
	assert.Regexp(t, `● proj +↓br`, frame)
	assert.NotContains(t, frame, "in sync")
	assert.Contains(t, frame, "↓2 on VM branch dev · m merges it into main")
	assert.Contains(t, frame, "↓1 on VM branch feature · git switch feature, then m")
	assert.Contains(t, frame, "↓3 on VM branch x␛[2J · m merges it into main")
	assert.NotContains(t, frame, "\x1b[2J")
	assert.Contains(t, frame, "4 more VM branch(es) not checked")

	notes := ansi.Strip(strings.Join(o.syncNotes(o.infos["proj"]), "\n"))
	assert.Contains(t, notes, "⚠ ↓2 fetched VM commit(s) on dev not merged yet (m merges it into main)")
	assert.Contains(t, notes, "⚠ ↓1 fetched VM commit(s) on feature not merged yet (git switch feature, then m)")
}

func TestVMInfoReviewBranch(t *testing.T) {
	others := []BranchCommits{{Branch: "feature", Commits: 1, OnHost: true}, {Branch: "dev", Commits: 2}}
	tests := []struct {
		name string
		info VMInfo
		want string
	}{
		{"current has commits", VMInfo{Branch: "main", Incoming: 1, OtherBranches: others}, "main"},
		{"first without host branch", VMInfo{Branch: "main", Incoming: 0, OtherBranches: others}, "dev"},
		{"current unknown", VMInfo{Branch: "main", Incoming: -1, OtherBranches: others}, "dev"},
		{"only branches the host has", VMInfo{Branch: "main", OtherBranches: others[:1]}, "main"},
		{"none", VMInfo{Branch: "main"}, "main"},
		{"skips diverged", VMInfo{Branch: "main", OtherBranches: []BranchCommits{{Branch: "a", Commits: 1, Diverged: true}, {Branch: "b", Commits: 1}}}, "b"},
		{"only diverged", VMInfo{Branch: "main", OtherBranches: []BranchCommits{{Branch: "a", Commits: 1, Diverged: true}}}, "main"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.info.ReviewBranch())
		})
	}
}

func TestOtherBranchActionDiverged(t *testing.T) {
	info := VMInfo{Branch: "main", OtherBranches: []BranchCommits{{Branch: "dev", Commits: 2, Diverged: true}}}
	assert.Equal(t, "diverged from main: rebase it onto host/main in the VM (p puts it there), then m",
		otherBranchAction(info, info.OtherBranches[0]))
}

func TestOverviewPicksReviewBranch(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), repo: newRepo(t), infos: map[string]VMInfo{
		"proj": {
			Branch: "main", Incoming: 1, Dirty: -1, HostDirty: -1,
			OtherBranches: []BranchCommits{
				{Branch: "dev", Commits: 2},
				{Branch: "feature", Commits: 1, OnHost: true},
				{Branch: "old", Commits: 4, Diverged: true},
				{Branch: "x\x1b[2J", Commits: 3},
			},
		},
	}}
	o := newOverview(t, b)
	assert.Equal(t, []string{"main", "dev", "x\x1b[2J"}, o.infos["proj"].MergeCandidates())

	// Several candidates: m asks first, nothing is fetched yet.
	assert.Nil(t, o.handleKey("m"))
	require.NotNil(t, o.pick)
	assert.Empty(t, b.actions)
	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "Which VM branch should main be fast-forwarded to?")
	assert.Contains(t, frame, "▸ 1 vm/main  ↓1")
	assert.Contains(t, frame, "2 vm/dev  ↓2")
	assert.Contains(t, frame, "3 vm/x␛[2J  ↓3")
	assert.NotContains(t, frame, "vm/feature")
	assert.NotContains(t, frame, "vm/old")

	// esc cancels.
	o.handleKey("esc")
	assert.Nil(t, o.pick)
	assert.Empty(t, b.reviewed)

	// Arrows move, enter fetches and reviews the chosen branch.
	o.handleKey("m")
	o.handleKey("down")
	o.handleKey("down")
	o.handleKey("down") // Stays on the last one.
	o.handleKey("up")
	drive(t, o, o.handleKey("enter"))
	assert.Nil(t, o.pick)
	assert.Equal(t, []string{"fetch proj"}, b.actions)
	assert.Equal(t, []string{"dev"}, b.reviewed)
	require.NotNil(t, o.review)
}

func TestOverviewPickByNumberAndClick(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), repo: newRepo(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Incoming: 0, OtherBranches: []BranchCommits{{Branch: "a", Commits: 1}, {Branch: "b", Commits: 1}}},
	}}
	o := newOverview(t, b)
	o.handleKey("m")
	o.handleKey("9") // Out of range: ignored.
	require.NotNil(t, o.pick)
	drive(t, o, o.handleKey("2"))
	assert.Equal(t, []string{"b"}, b.reviewed)

	// The cancel button of the dialog.
	o.review = nil
	o.handleKey("m")
	require.NotNil(t, o.pick)
	_, buttons, row := o.pickDialog()
	require.Len(t, buttons, 2)
	drive(t, o, o.click(buttons[1].x0, row))
	assert.Nil(t, o.pick)
	assert.Equal(t, []string{"b"}, b.reviewed)
}

func TestOverviewSingleCandidateSkipsPick(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), repo: newRepo(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Incoming: 0, OtherBranches: []BranchCommits{{Branch: "dev", Commits: 1}, {Branch: "f", Commits: 1, OnHost: true}}},
	}}
	o := newOverview(t, b)
	drive(t, o, o.handleKey("m"))
	assert.Nil(t, o.pick)
	assert.Equal(t, []string{""}, b.reviewed, "the backend picks the default after the fetch")
}

func (f *fakeBackend) MountCommand(vm inventory.VM, source, name string) (*exec.Cmd, error) {
	f.actions = append(f.actions, strings.TrimSpace(ActionMount+" "+vm.Name+" "+source+" "+name))
	return exec.Command("sh", "-c", "echo mounted"), nil
}

func (f *fakeBackend) UnmountCommand(vm inventory.VM, name string, force bool) (*exec.Cmd, error) {
	call := ActionUnmount + " " + vm.Name + " " + name
	if force {
		call += " --force"
	}
	f.actions = append(f.actions, call)
	return exec.Command("sh", "-c", "echo unmounted"), nil
}

func TestOverviewInitialSelection(t *testing.T) {
	tests := []struct {
		name      string
		opts      Options
		want      string
		wantFresh []string
	}{
		{name: "none", want: "proj", wantFresh: []string{"proj"}},
		{name: "workspace", opts: Options{SelectWorkspace: "/work/idle"}, want: "idle", wantFresh: []string{"idle"}},
		{name: "vm flag", opts: Options{SelectVM: "old", SelectWorkspace: "/work/idle"}, want: "old", wantFresh: []string{"old"}},
		{name: "unknown vm falls back to workspace", opts: Options{SelectVM: "nope", SelectWorkspace: "/work/idle"},
			want: "idle", wantFresh: []string{"idle"}},
		{name: "unknown workspace", opts: Options{SelectWorkspace: "/elsewhere"}, want: "proj", wantFresh: []string{"proj"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &fakeBackend{inv: newFakeInventory(t)}
			o := NewOverview(b, tt.opts)
			o.Update(tea.WindowSizeMsg{Width: 140, Height: 32})
			drive(t, o, o.scan())

			vm, ok := o.selected()
			require.True(t, ok)
			assert.Equal(t, tt.want, vm.Name)
			assert.Equal(t, tt.wantFresh, b.infoSelected, "the first scan fetches the selected VM's details fresh")

			// Only once: later scans keep the user's choice.
			selectByName(t, o, "proj")
			drive(t, o, o.scan())
			vm, _ = o.selected()
			assert.Equal(t, "proj", vm.Name)
		})
	}
}

func TestOverviewLogCycle(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	vm, _ := o.selected()
	require.NoError(t, os.MkdirAll(vm.Paths.Runtime, 0o700))
	files := map[string]string{
		vm.Paths.DaemonLog():          "daemon now",
		vm.Paths.ConsoleLog():         "console now",
		vm.Paths.PreviousDaemonLog():  "daemon before",
		vm.Paths.PreviousConsoleLog(): "console \x1b[2Jbefore",
	}
	for path, content := range files {
		require.NoError(t, os.WriteFile(path, []byte(content+"\n"), 0o600))
	}

	steps := []struct{ title, line string }{
		{"[3] Daemon log ", "daemon now"},
		{"[3] Console log ", "console now"},
		{"[3] Daemon log (previous boot)", "daemon before"},
		{"[3] Console log (previous boot)", "console ␛[2Jbefore"},
		{"[3] Output", ""},
	}
	for _, step := range steps {
		drive(t, o, o.handleKey("l"))
		frame := ansi.Strip(o.View().Content)
		assert.Contains(t, frame, step.title)
		if step.line != "" {
			assert.Equal(t, []string{step.line}, o.logLines, "guest output neutralized")
		}
	}

	// Without a previous boot the panel says so.
	require.NoError(t, os.Remove(vm.Paths.PreviousDaemonLog()))
	o.mode = outputPrevDaemonLog
	o.loadLog()
	require.Len(t, o.logLines, 1)
	assert.Contains(t, o.logLines[0], "(no log: ")
}
