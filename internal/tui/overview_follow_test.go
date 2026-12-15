package tui

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// After merging a VM branch into another host branch, the UI offers to push that branch
// and switch the VM to it.
func TestOverviewFollowAfterMerge(t *testing.T) {
	tests := []struct {
		name string
		msg  mergeDoneMsg
		// prepare changes the overview before the merge ends.
		prepare    func(o *Overview)
		wantDialog bool
		wantStatus string
	}{
		{name: "another branch of a running VM", msg: mergeDoneMsg{key: "proj", branch: "feature", into: "main"}, wantDialog: true},
		{name: "the branch of the same name", msg: mergeDoneMsg{key: "proj", branch: "main", into: "main"},
			wantStatus: "merged – push from the host"},
		{name: "branches unknown", msg: mergeDoneMsg{key: "proj"}, wantStatus: "merged – push from the host"},
		{name: "stopped VM", msg: mergeDoneMsg{key: "idle", branch: "feature", into: "main"},
			wantStatus: "merged – push from the host"},
		{name: "VM gone", msg: mergeDoneMsg{key: "none", branch: "feature", into: "main"},
			wantStatus: "merged – push from the host"},
		{name: "failed merge", msg: mergeDoneMsg{key: "proj", branch: "feature", into: "main", err: assert.AnError},
			wantStatus: "merge failed"},
		{name: "another dialog is open", msg: mergeDoneMsg{key: "proj", branch: "feature", into: "main"},
			prepare:    func(o *Overview) { o.stop = &stopPrompt{vm: "idle"} },
			wantStatus: "'kastl push --switch' brings it to main"},
		{name: "a job of the VM runs", msg: mergeDoneMsg{key: "proj", branch: "feature", into: "main"},
			prepare:    func(o *Overview) { o.jobs["proj"] = &job{name: "fetch proj", action: ActionFetch} },
			wantStatus: "'kastl push --switch' brings it to main"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
			if tt.prepare != nil {
				tt.prepare(o)
			}
			o.Update(tt.msg)
			assert.Equal(t, tt.wantDialog, o.follow != nil)
			assert.Contains(t, o.status, tt.wantStatus)
		})
	}
}

func TestOverviewFollowDialog(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	// The branch name comes from the VM.
	o.Update(mergeDoneMsg{key: "proj", branch: "feat\x1b]52;c;AAAA\x07", into: "main"})
	require.NotNil(t, o.follow)
	assert.True(t, o.dialogOpen())

	view := o.View().Content
	assert.Contains(t, view, "Push and switch")
	assert.Contains(t, view, "kastl push --switch")
	assert.NotContains(t, view, "\x1b]52", "guest names are neutralized")

	// Declined: the hint names the command, nothing runs.
	assert.Nil(t, o.handleKey("n"))
	assert.Nil(t, o.follow)
	assert.Contains(t, o.status, "'kastl push --switch' brings it to main")
	assert.Empty(t, b.actions)

	// Confirmed: the push runs as a job of the VM.
	o.Update(mergeDoneMsg{key: "proj", branch: "feature", into: "main"})
	require.NotNil(t, o.follow)
	require.NotNil(t, o.handleKey("y"))
	assert.Nil(t, o.follow)
	assert.Equal(t, []string{ActionPushSwitch + " proj"}, b.actions)
	require.NotNil(t, o.jobs["proj"])
	assert.Equal(t, ActionPushSwitch, o.jobs["proj"].action)
	assert.True(t, strings.HasPrefix(progressLabel(ActionPushSwitch), "pushing"))
	assert.True(t, cancelable(ActionPushSwitch))
}

// The command pushes the branch checked out when it runs: not if the host switched since
// the dialog named the branch, and not into a VM that stopped meanwhile.
func TestOverviewFollowConfirmChecksAgain(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	o.infos["proj"] = VMInfo{Branch: "other"}
	o.follow = &followPrompt{vm: "proj", branch: "feature", into: "main"}
	assert.Nil(t, o.handleKey("y"))
	assert.Contains(t, o.status, "the host switched to other meanwhile")
	assert.Empty(t, b.actions)

	o.follow = &followPrompt{vm: "idle", branch: "feature", into: "main"}
	assert.Nil(t, o.handleKey("enter"))
	assert.Contains(t, o.status, "VM idle is not running now")
	assert.Empty(t, b.actions)
}
