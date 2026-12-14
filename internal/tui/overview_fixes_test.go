package tui

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/inventory"
)

// runUntilQuit feeds the messages of cmd and its follow-ups into the model and reports
// whether the model asked to quit.
func runUntilQuit(t *testing.T, o *Overview, cmd tea.Cmd) bool {
	t.Helper()
	for depth := 0; cmd != nil && depth < 200; depth++ {
		msg := cmd()
		switch msg := msg.(type) {
		case tea.QuitMsg:
			return true
		case nil, tickMsg, killJobMsg:
			return false
		case tea.BatchMsg:
			for _, c := range msg {
				if runUntilQuit(t, o, c) {
					return true
				}
			}
			return false
		default:
			_, cmd = o.Update(msg)
		}
	}
	return false
}

func TestOverviewQuitWithoutJobs(t *testing.T) {
	o := newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	cmd := o.handleKey("q")
	require.NotNil(t, cmd)
	assert.IsType(t, tea.QuitMsg{}, cmd())
}

func TestOverviewQuitCancelsJobsFirst(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), repo: t.TempDir(), scripts: map[string]string{ActionFetch: interruptibleScript}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	wait := nextMsg(t, o, o.handleKey("f")) // "ready"

	// Quitting asks first; "n" keeps the job.
	assert.Nil(t, o.handleKey("q"))
	require.True(t, o.confirmQuit)
	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "Still running: fetch proj.")
	assert.Nil(t, o.handleKey("n"))
	assert.False(t, o.confirmQuit)
	require.NotNil(t, o.jobs["proj"])
	assert.False(t, o.jobs["proj"].cancelled)

	// "y" cancels the job; the UI quits once it ended, not before (its output pipe).
	assert.Nil(t, o.handleKey("q"))
	kill := o.handleKey("y")
	require.NotNil(t, kill)
	assert.True(t, o.quitting)
	assert.True(t, o.jobs["proj"].cancelled)
	assert.True(t, runUntilQuit(t, o, wait), "quits after the cancelled job ended")
	assert.Empty(t, o.jobs)
	assert.Contains(t, outputText(o, "proj"), "interrupted")
}

func TestOverviewQuitWaitsForUncancelableJobs(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), repo: t.TempDir(), scripts: map[string]string{ActionStop: interruptibleScript}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	require.Nil(t, o.handleKey("S")) // Asks before stopping the running VM.
	wait := nextMsg(t, o, o.handleKey("y"))

	assert.Nil(t, o.handleKey("q"), "a half-done stop or destroy must not be killed")
	assert.False(t, o.confirmQuit)
	assert.Contains(t, o.status, "wait for stop proj to finish before quitting")

	require.NoError(t, signalJob(o.jobs["proj"], 2)) // Let the test job end.
	drive(t, o, wait)
}

func TestOverviewSelectionFollowsVMAcrossScans(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	selectByName(t, o, "idle")

	// A VM appears above the selected one (the list is sorted by name).
	inv := *b.inv
	inv.VMs = append([]inventory.VM{{Name: "aaa", Paths: b.inv.VMs[0].Paths, Workspace: "/work/aaa", State: inventory.StateActive}}, b.inv.VMs...)
	b.inv = &inv
	drive(t, o, o.scan())
	vm, ok := o.selected()
	require.True(t, ok)
	assert.Equal(t, "idle", vm.Name)

	// The selected VM disappears: the row index is kept within bounds.
	inv.VMs = inv.VMs[:2]
	drive(t, o, o.scan())
	_, ok = o.selected()
	assert.True(t, ok)
}

func TestOverviewDestroyRechecksState(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	selectByName(t, o, "idle")
	assert.Nil(t, o.handleKey("D"))
	require.NotNil(t, o.destroy)
	for _, r := range "idle" {
		o.handleKey(string(r))
	}

	// Started from a terminal while the dialog was open.
	b.inv.VMs[2].PID = 777
	drive(t, o, o.scan())
	assert.Nil(t, o.handleKey("enter"))
	assert.Contains(t, o.status, "VM idle is running now – destroy cancelled")
	assert.NotContains(t, strings.Join(b.actions, ","), "destroy")
}

func TestOverviewHiddenActionsWaitForJob(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), repo: t.TempDir(), scripts: map[string]string{ActionStart: interruptibleScript}}
	o := newOverview(t, b)
	selectByName(t, o, "idle")
	wait := nextMsg(t, o, o.handleKey("S"))

	for _, key := range []string{"c", "m"} {
		assert.Nil(t, o.handleKey(key), key)
		assert.Contains(t, o.status, "wait for start idle to finish", key)
	}
	assert.Nil(t, o.review)

	require.NoError(t, signalJob(o.jobs["idle"], 2))
	drive(t, o, wait)
}

func TestOverviewLogKeepsScrollPosition(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	selectByName(t, o, "idle")
	vm, _ := o.selected()
	require.NoError(t, os.MkdirAll(vm.Paths.Runtime, 0o700))
	writeLines := func(n int) {
		var sb strings.Builder
		for i := range n {
			fmt.Fprintf(&sb, "line %d\n", i)
		}
		require.NoError(t, os.WriteFile(vm.Paths.DaemonLog(), []byte(sb.String()), 0o600))
	}
	writeLines(100)
	o.mode = outputDaemonLog
	o.loadLog()
	height := o.outputHeight()
	assert.Equal(t, 100-height, o.logOff, "starts at the end")

	o.scrollOutput(-5)
	writeLines(110)
	drive(t, o, o.scan()) // The periodic refresh reloads the log.
	lines, off := o.visibleOutput()
	assert.Equal(t, 110-height-5, off, "stays 5 lines above the end")
	assert.Equal(t, fmt.Sprintf("line %d", 110-height-5), ansi.Strip(lines[off]))

	// Back at the end it follows again.
	o.scrollOutput(5)
	writeLines(120)
	drive(t, o, o.scan())
	_, off = o.visibleOutput()
	assert.Equal(t, 120-height, off)
}

func TestOverviewGitPushRefusesUpstreamOfAnotherName(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {Branch: "feature", Head: "abc", Upstream: "origin/main", PushRemote: "origin", Unpushed: 1, Incoming: -1, Outgoing: -1, Dirty: -1},
	}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	drive(t, o, o.handleKey("P"))
	assert.Nil(t, o.gitPush, "never pushes feature into main")
	assert.Contains(t, o.status, "feature tracks origin/main under another name – push it from a terminal")
	assert.Empty(t, b.pushes)
}

func TestOverviewGitPushFailureShowsOutput(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Head: "abc", Upstream: "origin/main", PushRemote: "origin", Unpushed: 1, Incoming: -1, Outgoing: -1, Dirty: -1},
	}, scripts: map[string]string{ActionGitPush: "echo 'Permission denied \x1b[2J' >&2; exit 128"}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	drive(t, o, o.handleKey("P"))
	drive(t, o, o.handleKey("y"))
	assert.Equal(t, "git push proj failed", o.status)
	out := outputText(o, "proj")
	assert.Contains(t, out, "Permission denied", "stderr is kept for [3]")
	assert.NotContains(t, out, "\x1b[2J", "neutralized")
	assert.Contains(t, out, "✗ git push proj: sh: exit status 128")
}

func TestOverviewGitPushResultIgnoresTerminalErrors(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Head: "abc", Upstream: "origin/main", PushRemote: "origin", Unpushed: 1, Incoming: -1, Outgoing: -1, Dirty: -1},
	}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")

	// The push ran, then the UI could not take the terminal back: still a success.
	o.exec = func(c tea.ExecCommand, fn tea.ExecCallback) tea.Cmd {
		return func() tea.Msg {
			c.SetStdout(io.Discard)
			_ = c.Run() // Reported through the command.
			return fn(errors.New("restore terminal"))
		}
	}
	drive(t, o, o.handleKey("P"))
	drive(t, o, o.handleKey("y"))
	assert.Contains(t, outputText(o, "proj"), "pushed\n✓ git push proj")

	// The terminal could not be handed over: nothing ran.
	o.exec = func(_ tea.ExecCommand, fn tea.ExecCallback) tea.Cmd {
		return func() tea.Msg { return fn(errors.New("release terminal")) }
	}
	drive(t, o, o.handleKey("P"))
	drive(t, o, o.handleKey("y"))
	assert.Contains(t, outputText(o, "proj"), "✗ git push proj: release terminal")
}

func TestOverviewGitPushAbortsQuitting(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), infos: map[string]VMInfo{
		"proj": {Branch: "main", Head: "abc", Upstream: "origin/main", PushRemote: "origin", Unpushed: 1, Incoming: -1, Outgoing: -1, Dirty: -1},
	}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	drive(t, o, o.handleKey("P"))
	o.quitting = true // Cancelled jobs of other VMs are ending.
	drive(t, o, o.handleKey("y"))
	assert.False(t, o.quitting, "the user went on working")
}

func TestTerminalCommandBoundsKeptOutput(t *testing.T) {
	var terminal bytes.Buffer
	run := &terminalCommand{cmd: exec.Command("sh", "-c", fmt.Sprintf("head -c %d /dev/zero | tr '\\0' x; echo; echo tail", maxOutputBytes+10)), title: "$ big"}
	run.SetStdin(nil)
	run.SetStdout(&terminal)
	run.SetStderr(io.Discard)
	require.NoError(t, run.Run())
	assert.Equal(t, len("$ big\n")+maxOutputBytes+10+len("\ntail\n"), terminal.Len(), "the terminal gets everything")
	lines := run.lines()
	require.Len(t, lines, 2)
	assert.True(t, strings.HasSuffix(lines[0], lineCutNote))
	assert.Equal(t, "(further output not shown)", lines[1])
}

func TestOverviewLateReviewDoesNotTakeKeys(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), repo: newRepo(t)}
	o := newOverview(t, b)
	selectByName(t, o, "idle")

	load := o.handleKey("m") // Stopped VM: the review is loaded in the background.
	require.NotNil(t, load)
	o.Update(tea.KeyPressMsg(keyFor("D"))) // Meanwhile: the destroy dialog, typing a name.
	require.NotNil(t, o.destroy)
	o.Update(load())
	assert.Nil(t, o.review, "the review must not take the keys typed into the dialog")
	require.NotNil(t, o.pendingReview)
	assert.Contains(t, o.status, "review of idle is ready")

	o.Update(tea.KeyPressMsg(keyFor("esc")))
	assert.Nil(t, o.destroy)
	o.Update(tea.KeyPressMsg(keyFor("m")))
	require.NotNil(t, o.review, "m opens the loaded review")
	assert.Nil(t, o.pendingReview)
}

func TestOverviewReviewOpensWithoutOtherKeys(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), repo: newRepo(t)}
	o := newOverview(t, b)
	selectByName(t, o, "idle")
	drive(t, o, o.handleKey("m"))
	require.NotNil(t, o.review)
}

func TestMergeConfirmIgnoresEnter(t *testing.T) {
	m := newModel(t)
	press(m, "space") // Mark the sensitive file as seen.
	press(m, "m")
	require.True(t, m.confirm)
	press(m, "enter")
	assert.False(t, m.confirm, "enter cancels, only y merges")
}

func TestOverviewPruneDialogListsAndNeedsY(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), scripts: map[string]string{ActionDryRun: "echo 'VM old (/gone)'; echo 'image localhost/kastl-old:latest'"}}
	o := newOverview(t, b)
	drive(t, o, o.handleKey("x"))
	require.True(t, o.confirmPrune)
	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "VM old (/gone)", "the list is shown in the dialog")
	assert.Contains(t, frame, "image localhost/kastl-old:latest")

	drive(t, o, o.handleKey("enter"))
	assert.False(t, o.confirmPrune)
	assert.NotContains(t, b.actions, ActionPrune, "enter must not prune")
}

func TestOverviewQuitWhileQuittingWaitsForNewUncancelableJobs(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), repo: t.TempDir(), scripts: map[string]string{
		ActionFetch: interruptibleScript, ActionStop: interruptibleScript,
	}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	nextMsg(t, o, o.handleKey("f"))
	o.handleKey("q")
	o.handleKey("y") // Cancelling the fetch, quitting when it ended.
	require.True(t, o.quitting)

	// Meanwhile a stop of another VM started; it cannot be cancelled, so a second q waits.
	o.jobs["other"] = &job{name: "stop other", action: ActionStop}
	assert.Nil(t, o.handleKey("q"))
	assert.Contains(t, o.status, "wait for stop other to finish before quitting")
	delete(o.jobs, "other")
	require.NoError(t, signalJob(o.jobs["proj"], 9))
}

func TestOverviewMergeBlocksQuitAndActions(t *testing.T) {
	o := newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	selectByName(t, o, "proj")
	o.merging["proj"] = true
	assert.Nil(t, o.handleKey("q"))
	assert.Contains(t, o.status, "wait for merge proj to finish")
	assert.Nil(t, o.handleKey("p"))
	assert.Contains(t, o.status, "wait for the merge of proj to finish")
	o.Update(mergeDoneMsg{key: "proj"})
	assert.Empty(t, o.merging)
}

func TestOverviewNoStopNotesWhenBusy(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), repo: t.TempDir(),
		scripts: map[string]string{ActionFetch: interruptibleScript},
		infos:   map[string]VMInfo{"proj": {Dirty: 3, Incoming: -1, Outgoing: -1, Unpushed: -1, Behind: -1}}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	nextMsg(t, o, o.handleKey("f"))
	o.handleKey("S") // Stop while the fetch runs: refused.
	assert.Contains(t, o.status, "wait for fetch proj")
	assert.NotContains(t, outputText(o, "proj"), "uncommitted")
	require.NoError(t, signalJob(o.jobs["proj"], 9))
}

func TestLineQueueKeepsNewestWithoutBlocking(t *testing.T) {
	q := newLineQueue(3)
	for i := range 5 {
		q.push(fmt.Sprint(i)) // Never blocks, nobody reads yet.
	}
	q.close()
	var got []string
	for {
		line, ok := q.pop()
		if !ok {
			break
		}
		got = append(got, line)
	}
	assert.Equal(t, []string{"2", "3", "4"}, got)
}

func TestOverviewJobStartedWhileQuittingAbortsQuit(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), repo: t.TempDir(), scripts: map[string]string{
		ActionFetch: interruptibleScript, ActionStart: interruptibleScript,
	}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	wait := nextMsg(t, o, o.handleKey("f"))
	o.handleKey("q")
	o.handleKey("y") // Cancelling the fetch, quitting when it ended.
	require.True(t, o.quitting)

	// The user goes on: a new start must neither be cut off nor make a later q quit at once.
	selectByName(t, o, "idle")
	startWait := nextMsg(t, o, o.handleKey("S"))
	assert.False(t, o.quitting)
	assert.Contains(t, o.status, "quitting aborted: start idle started")
	assert.False(t, runUntilQuit(t, o, wait), "the end of the cancelled fetch does not quit")
	assert.Nil(t, o.handleKey("q"), "q asks again")
	assert.True(t, o.confirmQuit)

	o.handleKey("n")
	require.NoError(t, signalJob(o.jobs["idle"], 9))
	drive(t, o, startWait)
}

func TestOverviewQuitAllCancelledQuitsAtOnce(t *testing.T) {
	o := newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	o.quitting = true
	o.jobs["proj"] = &job{name: "fetch proj", action: ActionFetch, cancelled: true}
	cmd := o.handleKey("q")
	require.NotNil(t, cmd)
	assert.IsType(t, tea.QuitMsg{}, cmd())

	// A job that was not cancelled makes q ask.
	o.jobs["idle"] = &job{name: "start idle", action: ActionStart}
	assert.Nil(t, o.handleKey("q"))
	assert.True(t, o.confirmQuit)
}

func TestOverviewQuitWaitsForRunningMerge(t *testing.T) {
	o := newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	o.quitting = true
	o.merging["proj"] = true

	// The last job ended, but the merge still runs.
	_, cmd := o.Update(jobDoneMsg{key: "gone"})
	if cmd != nil {
		assert.NotEqual(t, tea.QuitMsg{}, cmd(), "a running merge is not cut off")
	}

	_, cmd = o.Update(mergeDoneMsg{key: "proj"})
	require.NotNil(t, cmd)
	assert.IsType(t, tea.QuitMsg{}, cmd(), "quits once the merge ended")
}

func TestOverviewPendingReviewBelongsToItsProject(t *testing.T) {
	tests := []struct {
		name string
		// change happens between setting the review aside and pressing m.
		change   func(t *testing.T, o *Overview, b *fakeBackend)
		wantOpen bool
	}{
		{name: "unchanged", change: func(*testing.T, *Overview, *fakeBackend) {}, wantOpen: true},
		{
			name: "name reused by another project",
			change: func(t *testing.T, o *Overview, b *fakeBackend) {
				b.inv.VMs[2].Workspace = "/work/other"
				drive(t, o, o.scan())
			},
		},
		{
			name: "destroyed",
			change: func(t *testing.T, o *Overview, b *fakeBackend) {
				b.inv.VMs = b.inv.VMs[:2]
				drive(t, o, o.scan())
				b.inv = newFakeInventory(t) // Created again, maybe for another project.
				drive(t, o, o.scan())
			},
		},
		{
			name: "expired",
			change: func(_ *testing.T, o *Overview, _ *fakeBackend) {
				later := time.Now().Add(pendingReviewTTL)
				o.now = func() time.Time { return later }
			},
		},
		{
			name: "branch moved",
			change: func(t *testing.T, o *Overview, b *fakeBackend) {
				info := UnknownVMInfo()
				info.Branch, info.Head = "main", strings.Repeat("1", 40)
				b.infos = map[string]VMInfo{"idle": info}
				drive(t, o, o.scan())
			},
		},
		{
			name: "fetch of the VM",
			change: func(t *testing.T, o *Overview, _ *fakeBackend) {
				vm, ok := o.vmByName("idle")
				require.True(t, ok)
				drive(t, o, o.startJob("idle", ActionFetch, &vm, nil))
			},
		},
		{
			name: "job of another VM",
			change: func(t *testing.T, o *Overview, _ *fakeBackend) {
				vm, ok := o.vmByName("proj")
				require.True(t, ok)
				drive(t, o, o.startJob("proj", ActionFetch, &vm, nil))
			},
			wantOpen: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &fakeBackend{inv: newFakeInventory(t), repo: newRepo(t)}
			o := newOverview(t, b)
			selectByName(t, o, "idle")
			load := o.handleKey("m") // Stopped VM: the review is loaded in the background.
			require.NotNil(t, load)
			o.Update(tea.KeyPressMsg(keyFor("1"))) // Meanwhile the user does something else.
			o.Update(load())
			require.NotNil(t, o.pendingReview)

			tt.change(t, o, b)
			selectByName(t, o, "idle")
			o.Update(tea.KeyPressMsg(keyFor("m")))
			if tt.wantOpen {
				assert.NotNil(t, o.review, "m opens the loaded review")
				return
			}
			assert.Nil(t, o.review, "a stale review is never opened")
			assert.Nil(t, o.pendingReview)
			assert.Contains(t, o.status, "loading the review of idle", "it is loaded again")
		})
	}
}

func TestReadLines(t *testing.T) {
	long := strings.Repeat("x", 100)
	tests := []struct {
		name  string
		input string
		limit int
		want  []string
	}{
		{name: "lines", input: "a\nb\n", limit: 10, want: []string{"a", "b"}},
		{name: "last line without newline", input: "a\nb", limit: 10, want: []string{"a", "b"}},
		{name: "CRLF", input: "a\r\nb\r\n", limit: 10, want: []string{"a", "b"}},
		{name: "empty lines", input: "\n\n", limit: 10, want: []string{"", ""}},
		{name: "overlong line is cut", input: long + "\nnext\n", limit: 10, want: []string{"xxxxxxxxxx" + lineCutNote, "next"}},
		{name: "overlong last line", input: long, limit: 10, want: []string{"xxxxxxxxxx" + lineCutNote}},
		{name: "longer than the read buffer", input: strings.Repeat("y", 200<<10) + "\nend", limit: 3, want: []string{"yyy" + lineCutNote, "end"}},
		{name: "empty", input: "", limit: 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			err := readLines(strings.NewReader(tt.input), tt.limit, func(line string) { got = append(got, line) })
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// failingReader returns data, then an error.
type failingReader struct{ data string }

func (r *failingReader) Read(p []byte) (int, error) {
	if r.data == "" {
		return 0, errors.New("broken pipe")
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestReadLinesError(t *testing.T) {
	var got []string
	err := readLines(&failingReader{data: "a\npartial"}, 10, func(line string) { got = append(got, line) })
	require.ErrorContains(t, err, "broken pipe")
	assert.Equal(t, []string{"a", "partial"}, got)
}

func TestOutputIsBounded(t *testing.T) {
	tests := []struct {
		name      string
		line      string
		count     int
		wantLines int
	}{
		{name: "many lines", line: "x", count: maxOutputLines + 10, wantLines: maxOutputLines},
		{name: "many bytes", line: strings.Repeat("y", maxJobLineBytes), count: 2 * maxOutputBytes / maxJobLineBytes, wantLines: maxOutputBytes / maxJobLineBytes},
		{name: "overlong line", line: strings.Repeat("⟨U+0085⟩", maxJobLineBytes), count: 1, wantLines: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := &output{}
			for range tt.count {
				out.add(tt.line)
			}
			assert.Len(t, out.lines, tt.wantLines)
			total := 0
			for _, line := range out.lines {
				total += len(line)
				assert.LessOrEqual(t, len(line), maxOutputLineBytes)
			}
			assert.Equal(t, total, out.bytes)
			assert.LessOrEqual(t, out.bytes, maxOutputBytes)
		})
	}
}

func TestOutputWrapCache(t *testing.T) {
	out := &output{}
	out.add("short")
	out.add(strings.Repeat("word ", 10))
	rows := out.rows(20)
	assert.Equal(t, []string{"short", "word word word word", "word word word word", "word word"}, trimAll(rows))

	// New lines are wrapped on the next use, dropped ones leave the cache too.
	for i := range maxOutputLines {
		out.add(fmt.Sprintf("line %d", i))
	}
	rows = out.rows(20)
	require.Len(t, rows, maxOutputLines)
	assert.Equal(t, "line 0", rows[0])
	assert.Len(t, out.wrapped, len(out.lines))

	// Another width wraps everything again.
	out.add(strings.Repeat("z", 30))
	rows = out.rows(10)
	assert.Equal(t, []string{"zzzzzzzzzz", "zzzzzzzzzz", "zzzzzzzzzz"}, rows[len(rows)-3:])
}

// trimAll removes trailing spaces of every line.
func trimAll(lines []string) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = strings.TrimRight(line, " ")
	}
	return out
}

func TestOverviewQuitAnywayWhileOnlyMerging(t *testing.T) {
	now := time.Now()
	o := newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	o.now = func() time.Time { return now }
	o.merging["proj"] = true
	assert.Nil(t, o.handleKey("q"))
	assert.Contains(t, o.status, "quit again to leave anyway")
	assert.NotNil(t, o.handleKey("q"), "the second quit leaves although the merge hangs")

	// A habitual q long after the first one does not cut the merge off.
	o = newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	o.now = func() time.Time { return now }
	o.merging["proj"] = true
	assert.Nil(t, o.handleKey("q"))
	now = now.Add(time.Minute)
	assert.Nil(t, o.handleKey("q"), "the first q expired")
	assert.NotNil(t, o.handleKey("q"))

	// A running cancelable job is never cut off: quitting waits for the merge.
	o = newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	o.merging["proj"] = true
	o.jobs["other"] = &job{name: "start other", action: ActionStart}
	assert.Nil(t, o.handleKey("q"))
	assert.Nil(t, o.handleKey("q"))
	assert.Contains(t, o.status, "wait for merge proj to finish before quitting")
	delete(o.jobs, "other")

	// A finished merge disarms it.
	o = newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	o.merging["proj"] = true
	o.merging["other"] = true
	assert.Nil(t, o.handleKey("q"))
	o.Update(mergeDoneMsg{key: "proj"})
	o.Update(mergeDoneMsg{key: "other"})
	assert.True(t, o.forceQuitArmedAt.IsZero())
}

func TestOverviewQuitDoneWaitsForOpenReview(t *testing.T) {
	o := newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	o.quitting = true
	assert.True(t, o.quitDone())
	o.review = &MergeReview{}
	assert.False(t, o.quitDone(), "quitting would lose the seen marks of the open review")
}
