package tui

import (
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// interruptibleScript exits on SIGINT like a kastl command cancelling its context; the
	// foreground sleep is in the same process group and is interrupted too.
	interruptibleScript = `trap 'echo interrupted; exit 130' INT; echo ready; while :; do sleep 0.1; done`
	// stubbornScript ignores SIGINT (sleep inherits that), so only SIGKILL ends it.
	stubbornScript = `trap '' INT; echo ready; sleep 30`
)

// nextMsg runs a job wait command once and feeds its message into the model. It returns
// the follow-up command.
func nextMsg(t *testing.T, o *Overview, cmd tea.Cmd) tea.Cmd {
	t.Helper()
	require.NotNil(t, cmd)
	_, next := o.Update(cmd())
	return next
}

func TestOverviewCancelJob(t *testing.T) {
	tests := []struct {
		name   string
		vm     string
		key    string
		action string
		job    string
	}{
		{name: "start", vm: "idle", key: "S", action: ActionStart, job: "start idle"},
		{name: "fetch", vm: "proj", key: "f", action: ActionFetch, job: "fetch proj"},
		// The follow-up (opening the review) must not run after a cancelled fetch.
		{name: "review fetch", vm: "proj", key: "m", action: ActionFetch, job: "fetch proj"},
		{name: "push", vm: "proj", key: "p", action: ActionPush, job: "push proj"},
		{name: "zed", vm: "proj", key: "z", action: ActionZed, job: "zed proj"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &fakeBackend{inv: newFakeInventory(t), repo: t.TempDir(), scripts: map[string]string{tt.action: interruptibleScript}}
			o := newOverview(t, b)
			selectByName(t, o, tt.vm)

			wait := nextMsg(t, o, o.handleKey(tt.key)) // "ready": the trap is installed.
			assert.Contains(t, ansi.Strip(o.viewFooter()), "a cancel "+tt.action)

			assert.Nil(t, o.handleKey("a"))
			require.NotNil(t, o.cancel)
			frame := ansi.Strip(o.View().Content)
			assert.Contains(t, frame, "Cancel · "+tt.vm)
			assert.Contains(t, frame, "Interrupt "+tt.job+" like Ctrl-C")

			kill := o.handleKey("y")
			require.NotNil(t, kill, "the SIGKILL escalation is scheduled")
			assert.Nil(t, o.cancel)
			assert.True(t, o.jobs[tt.vm].cancelled)
			assert.NotContains(t, ansi.Strip(o.viewFooter()), "a cancel", "a job is cancelled once")
			assert.Contains(t, ansi.Strip(o.View().Content), "cancelling "+tt.action+"…")

			drive(t, o, wait)
			assert.Empty(t, o.jobs)
			out := outputText(o, tt.vm)
			assert.Contains(t, out, "cancelling "+tt.job+"…")
			assert.Contains(t, out, "interrupted")
			assert.Contains(t, out, "✗ "+tt.job+": cancelled")
			assert.Equal(t, tt.job+" cancelled", o.status)
			assert.Nil(t, o.review)
		})
	}
}

func TestOverviewCancelJobKillsAfterDelay(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), scripts: map[string]string{ActionStart: stubbornScript}}
	o := newOverview(t, b)
	selectByName(t, o, "idle")

	wait := nextMsg(t, o, o.handleKey("S"))
	o.handleKey("a")
	require.NotNil(t, o.handleKey("y"))
	j := o.jobs["idle"]
	require.NotNil(t, j)

	// The tick of the escalation is not waited for: its message is delivered directly.
	o.Update(killJobMsg{key: "idle", job: j})
	drive(t, o, wait)
	assert.Empty(t, o.jobs)
	out := outputText(o, "idle")
	assert.Contains(t, out, "start idle did not stop within 1m15s: killed")
	assert.Contains(t, out, "✗ start idle: cancelled")

	// A late escalation for a finished job does nothing, even if another job runs now.
	b.scripts = nil
	next := o.handleKey("S")
	require.NotNil(t, next)
	o.Update(killJobMsg{key: "idle", job: j})
	drive(t, o, next)
	assert.Contains(t, outputText(o, "idle"), "✓ start idle")
}

func TestOverviewCancelDialogKeepsJob(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), scripts: map[string]string{ActionFetch: interruptibleScript}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	wait := nextMsg(t, o, o.handleKey("f"))

	o.handleKey("a")
	assert.Nil(t, o.handleKey("n"))
	assert.Nil(t, o.cancel)
	assert.Equal(t, "still running", o.status)
	require.NotNil(t, o.jobs["proj"])
	assert.False(t, o.jobs["proj"].cancelled)

	// Clicking the dialog button works too.
	o.handleKey("a")
	_, buttons, row := o.cancelDialog()
	require.Len(t, buttons, 2)
	assert.NotNil(t, o.click(buttons[0].x0, row))
	drive(t, o, wait)
	assert.Contains(t, outputText(o, "proj"), "✗ fetch proj: cancelled")
}

func TestOverviewCancelDialogClosesWhenJobEnds(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), scripts: map[string]string{ActionFetch: "echo ready; read -r _ || true"}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	wait := nextMsg(t, o, o.handleKey("f"))

	o.handleKey("a")
	require.NotNil(t, o.cancel)
	drive(t, o, wait) // stdin is closed: read ends and the job succeeds.
	assert.Nil(t, o.cancel)
	assert.Contains(t, outputText(o, "proj"), "✓ fetch proj")
}

func TestOverviewRefusesCancel(t *testing.T) {
	tests := []struct {
		name       string
		vm         string
		key        string
		confirm    bool // The key opens a question answered with y.
		wantStatus string
	}{
		{name: "no job", vm: "proj", wantStatus: "nothing to cancel"},
		{name: "stop", vm: "proj", key: "S", confirm: true, wantStatus: "stop proj cannot be cancelled"},
		{name: "restart", vm: "proj", key: "R", confirm: true, wantStatus: "restart proj cannot be cancelled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &fakeBackend{inv: newFakeInventory(t), scripts: map[string]string{
				ActionStop: interruptibleScript, ActionRestart: interruptibleScript,
			}}
			o := newOverview(t, b)
			selectByName(t, o, tt.vm)
			var wait tea.Cmd
			if tt.key != "" {
				cmd := o.handleKey(tt.key)
				if tt.confirm {
					require.Nil(t, cmd)
					cmd = o.handleKey("y")
				}
				wait = nextMsg(t, o, cmd)
				assert.NotContains(t, ansi.Strip(o.viewFooter()), "a cancel")
			}

			assert.Nil(t, o.handleKey("a"))
			assert.Nil(t, o.cancel)
			assert.Equal(t, tt.wantStatus, o.status)

			if j := o.jobs[tt.vm]; j != nil {
				require.NoError(t, signalJob(j, syscall.SIGKILL)) // Clean up the test job.
				drive(t, o, wait)
			}
		})
	}
}

func TestOverviewFinishStart(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	b.inv.VMs[0].SetupPending = true // proj runs, but its start did not finish.
	o := newOverview(t, b)
	selectByName(t, o, "proj")

	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "start did not finish – T completes it")
	footer := ansi.Strip(o.viewFooter())
	assert.Contains(t, footer, "T finish start")
	assert.Contains(t, footer, "S stop")

	drive(t, o, o.handleKey("T"))
	assert.Equal(t, []string{"start proj"}, b.actions)

	// Without a pending setup, T is refused for a running VM.
	b.inv.VMs[0].SetupPending = false
	b.actions = nil
	drive(t, o, o.scan())
	assert.Nil(t, o.handleKey("T"))
	assert.Empty(t, b.actions)
	assert.Equal(t, "VM proj is running", o.status)
	assert.NotContains(t, ansi.Strip(o.viewFooter()), "finish start")
}

func TestOverviewJobRunsInOwnSession(t *testing.T) {
	// Fields 5 and 6 of /proc/<pid>/stat are the process group and the session.
	script := `set -- $(cat /proc/$$/stat); [ "$5" = "$$" ] && [ "$6" = "$$" ] && echo own-session`
	b := &fakeBackend{inv: newFakeInventory(t), scripts: map[string]string{ActionFetch: script}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	drive(t, o, o.handleKey("f"))
	assert.Contains(t, outputText(o, "proj"), "own-session")
	assert.Contains(t, outputText(o, "proj"), "✓ fetch proj")
}

func TestOverviewFollowedOutputShowsLastLine(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t), scripts: map[string]string{ActionFetch: `seq 1 100`}}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	drive(t, o, o.handleKey("f"))
	before := o.outputHeight()

	// [2] grows after the output was appended: [3] shrinks and must still end with the
	// last line instead of cutting it off.
	b.infos = map[string]VMInfo{"proj": {Branch: "main", Incoming: 9,
		NewCommits: []string{"a 1", "b 2", "c 3", "d 4", "e 5"}, Mounts: make([]MountInfo, 4)}}
	drive(t, o, o.scan())
	require.Less(t, o.outputHeight(), before)
	lines, off := o.visibleOutput()
	shown := lines[off:min(off+o.outputHeight(), len(lines))]
	assert.Contains(t, ansi.Strip(shown[len(shown)-1]), "✓ fetch proj", "last lines: %q, output tail: %q", shown[len(shown)-2:], lines[len(lines)-3:])

	// Scrolling up starts from what is shown.
	o.scrollOutput(-1)
	lines, off = o.visibleOutput()
	assert.Equal(t, len(lines)-o.outputHeight()-1, off)
}

func TestKillDelay(t *testing.T) {
	// kastl start waits up to 60s for the daemon to stop a booting VM: no SIGKILL before.
	assert.Greater(t, killDelay(ActionStart), 60*time.Second)
	for _, action := range []string{ActionBuild, ActionFetch, ActionPush, ActionZed} {
		assert.Equal(t, cancelKillDelay, killDelay(action), action)
	}
}
