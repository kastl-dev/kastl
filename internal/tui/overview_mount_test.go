package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// typeText types text into the overview key by key, like a terminal.
func typeText(t *testing.T, o *Overview, text string) {
	t.Helper()
	for _, r := range text {
		drive(t, o, o.update(tea.KeyPressMsg{Code: r, Text: string(r)}))
	}
}

// pressNamed presses a named key (enter, tab, esc, backspace) in the overview.
func pressNamed(t *testing.T, o *Overview, code rune) {
	t.Helper()
	drive(t, o, o.update(tea.KeyPressMsg{Code: code}))
}

func TestOverviewMount(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	selectByName(t, o, "proj")

	require.Nil(t, o.handleKey("M"))
	require.NotNil(t, o.mount)
	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "Mount · proj")
	assert.Contains(t, frame, "(default: the directory's name)")

	// Letters that are keys elsewhere (q quits, S stops) go into the field.
	typeText(t, o, "~/refs/Sq")
	pressNamed(t, o, tea.KeyBackspace)
	pressNamed(t, o, tea.KeyTab)
	typeText(t, o, "docs")
	// A paste lands in the active field, without control characters.
	drive(t, o, o.update(tea.PasteMsg{Content: "-x\n\x1b"}))
	frame = ansi.Strip(o.View().Content)
	assert.Contains(t, frame, "~/refs/S")
	assert.Contains(t, frame, "/mnt/host/docs-x")
	assert.Empty(t, b.actions, "nothing runs before enter")

	pressNamed(t, o, tea.KeyEnter)
	assert.Nil(t, o.mount)
	assert.Equal(t, []string{"mount proj ~/refs/S docs-x"}, b.actions)
	assert.Contains(t, outputText(o, "proj"), "mounted")
}

func TestOverviewMountDialogKeys(t *testing.T) {
	tests := []struct {
		name       string
		keys       func(t *testing.T, o *Overview)
		wantStatus string
		wantOpen   bool
		wantPath   string
	}{
		{
			name:       "enter without a path",
			keys:       func(t *testing.T, o *Overview) { pressNamed(t, o, tea.KeyEnter) },
			wantStatus: "type the host directory to mount", wantOpen: true,
		},
		{
			name: "esc",
			keys: func(t *testing.T, o *Overview) {
				typeText(t, o, "/x")
				pressNamed(t, o, tea.KeyEscape)
			},
			wantStatus: "mount cancelled",
		},
		{
			name: "ctrl+w deletes the last element",
			keys: func(t *testing.T, o *Overview) {
				typeText(t, o, "/a/bc/")
				drive(t, o, o.update(tea.KeyPressMsg{Code: 'w', Mod: tea.ModCtrl}))
			},
			wantOpen: true, wantPath: "/a/",
		},
		{
			name: "ctrl+u clears",
			keys: func(t *testing.T, o *Overview) {
				typeText(t, o, "/a/bc")
				drive(t, o, o.update(tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl}))
			},
			wantOpen: true, wantPath: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &fakeBackend{inv: newFakeInventory(t)}
			o := newOverview(t, b)
			selectByName(t, o, "proj")
			o.handleKey("M")
			tt.keys(t, o)
			assert.Empty(t, b.actions)
			assert.Equal(t, tt.wantOpen, o.mount != nil)
			if tt.wantStatus != "" {
				assert.Equal(t, tt.wantStatus, o.status)
			}
			if o.mount != nil {
				assert.Equal(t, tt.wantPath, o.mount.path)
			}
		})
	}
}

func TestOverviewMountNeedsRunningVM(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	selectByName(t, o, "idle")
	o.handleKey("M")
	assert.Nil(t, o.mount)
	assert.Equal(t, "VM idle is not running", o.status)
	o.handleKey("U")
	assert.Nil(t, o.unmount)
}

func TestOverviewUnmount(t *testing.T) {
	infos := map[string]VMInfo{"proj": {
		Incoming: -1, Outgoing: -1, Dirty: -1, HostDirty: -1, Unpushed: -1, Behind: -1,
		Mounts: []MountInfo{
			{Source: "lib", Target: "~/proj/lib", ReadOnly: true},
			{Source: "/home/u/refs", Target: "/mnt/host/refs", ReadOnly: true, Runtime: true, Name: "refs"},
			{Source: "/home/u/docs\x1b[2J", Target: "/mnt/host/docs", ReadOnly: true, Runtime: true, Name: "docs"},
		},
	}}
	tests := []struct {
		name        string
		keys        []string
		wantActions []string
		wantStatus  string
	}{
		{name: "first", keys: []string{"enter"}, wantActions: []string{"unmount proj refs"}},
		{name: "second", keys: []string{"down", "y"}, wantActions: []string{"unmount proj docs"}},
		{name: "number", keys: []string{"2", "enter"}, wantActions: []string{"unmount proj docs"}},
		{name: "force", keys: []string{"f", "enter"}, wantActions: []string{"unmount proj refs --force"}},
		{name: "cancel", keys: []string{"f", "esc"}, wantStatus: "unmount cancelled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &fakeBackend{inv: newFakeInventory(t), infos: infos}
			o := newOverview(t, b)
			selectByName(t, o, "proj")

			frame := ansi.Strip(o.View().Content)
			assert.Contains(t, frame, "/home/u/refs → /mnt/host/refs (ro, kastl mount")
			assert.Contains(t, frame, "U unmount")

			require.Nil(t, o.handleKey("U"))
			require.NotNil(t, o.unmount)
			frame = ansi.Strip(o.View().Content)
			assert.Contains(t, frame, "Unmount · proj")
			assert.Contains(t, frame, "/mnt/host/docs ← /home/u/docs␛[2J", "host path shown neutralized")
			assert.Contains(t, frame, "advisory")
			assert.NotContains(t, frame, "~/proj/lib", "configured mounts are not offered")

			for _, key := range tt.keys {
				drive(t, o, o.handleKey(key))
			}
			assert.Equal(t, tt.wantActions, b.actions)
			assert.Nil(t, o.unmount)
			if tt.wantStatus != "" {
				assert.Equal(t, tt.wantStatus, o.status)
			}
		})
	}
}

func TestOverviewUnmountWithoutMounts(t *testing.T) {
	b := &fakeBackend{inv: newFakeInventory(t)}
	o := newOverview(t, b)
	selectByName(t, o, "proj")
	assert.NotContains(t, ansi.Strip(o.View().Content), "U unmount", "offered only with mounts")
	o.handleKey("U")
	assert.Nil(t, o.unmount)
	assert.Contains(t, o.status, "has no mounts of 'kastl mount'")
}
