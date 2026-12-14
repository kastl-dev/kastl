package tui

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/review"
)

// newRepo creates a repository whose "vm" branch changes a Go file and the Taskfile.
func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Ann", "GIT_AUTHOR_EMAIL=a@x",
			"GIT_COMMITTER_NAME=Ann", "GIT_COMMITTER_EMAIL=a@x")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	write := func(name, content string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}

	run("init", "-q", "-b", "main")
	write("main.go", "package main\n\nfunc main() {\n\tprintln(\"hello world\")\n}\n")
	write("Taskfile.yml", "version: 3\n")
	run("add", ".")
	run("commit", "-q", "-m", "base")
	run("checkout", "-q", "-b", "vm")
	write("main.go", "package main\n\nfunc main() {\n\tprintln(\"hello kastl world\")\n}\n")
	write("Taskfile.yml", "version: 3\ntasks: {}\n")
	run("commit", "-q", "-am", "vm work")
	run("checkout", "-q", "main")
	return dir
}

// press sends a key to the model, waits for background loads it started and returns its command.
func press(m *MergeReview, key string) tea.Cmd {
	_, cmd := m.Update(tea.KeyPressMsg(keyFor(key)))
	settle(m, cmd)
	return cmd
}

// settle runs cmd and feeds the results of background loads back into the model,
// like the bubbletea runtime does. Other messages (e.g. quit) are dropped.
func settle(m *MergeReview, cmd tea.Cmd) {
	for depth := 0; cmd != nil && depth < 50; depth++ {
		switch msg := cmd().(type) {
		case tea.BatchMsg:
			for _, c := range msg {
				settle(m, c)
			}
			return
		case diffLoadedMsg, filesLoadedMsg:
			_, cmd = m.Update(msg)
		default:
			return
		}
	}
}

// keyFor builds a key event for simple keys used in the tests.
func keyFor(key string) tea.Key {
	switch key {
	case "space":
		return tea.Key{Code: tea.KeySpace, Text: " "}
	case "tab":
		return tea.Key{Code: tea.KeyTab}
	default:
		r := []rune(key)[0]
		return tea.Key{Code: r, Text: key}
	}
}

func newModel(t *testing.T) *MergeReview {
	t.Helper()
	m, err := NewMergeReview(review.Source{Dir: newRepo(t), Base: "HEAD", Head: "vm"}, "merge · main ← vm")
	require.NoError(t, err)
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	return m
}

func TestMergeGate(t *testing.T) {
	m := newModel(t)
	require.Len(t, m.allFiles, 2)
	assert.Equal(t, "Taskfile.yml", m.files[0].Path, "sensitive files come first")
	assert.Equal(t, []string{"Taskfile.yml"}, m.unseenSensitive())

	// Merge is locked while the sensitive file is unseen.
	press(m, "m")
	assert.False(t, m.confirm)
	assert.Contains(t, m.status, "review 1 sensitive file")

	// Marking it as seen unlocks the merge and advances to the next file.
	press(m, "space")
	assert.Empty(t, m.unseenSensitive())
	assert.Equal(t, 1, m.file)

	press(m, "m")
	require.True(t, m.confirm)
	cmd := press(m, "y")
	assert.True(t, m.Merge)
	require.NotNil(t, cmd, "confirming quits the program")
}

func TestMergeSeenAll(t *testing.T) {
	m := newModel(t)
	require.Equal(t, []string{"Taskfile.yml"}, m.unseenSensitive())
	assert.Contains(t, ansi.Strip(m.View().Content), "A all seen", "offered while the merge is locked")

	// The help lists A and still fits completely.
	press(m, "?")
	help := ansi.Strip(m.View().Content)
	assert.Contains(t, help, "mark all files as seen without viewing them")
	assert.Contains(t, help, "Press any key or click to close.")
	press(m, "q")
	require.False(t, m.help)

	// A asks first; anything but y marks nothing.
	press(m, "A")
	require.True(t, m.confirmSeenAll)
	frame := ansi.Strip(m.View().Content)
	assert.Contains(t, frame, "Mark all 2 unseen file(s) as seen without viewing them?")
	assert.Contains(t, frame, "⚠ 1 of them run or are evaluated on the host.")
	press(m, "enter")
	assert.False(t, m.confirmSeenAll)
	assert.Equal(t, "nothing marked", m.status)
	assert.Equal(t, []string{"Taskfile.yml"}, m.unseenSensitive())
	assert.False(t, m.Merge)

	// y marks every file in 'all changes' and unlocks the merge, which still asks.
	press(m, "A")
	require.True(t, m.confirmSeenAll)
	assert.Nil(t, press(m, "y"), "confirming does not quit")
	assert.False(t, m.confirmSeenAll)
	assert.Equal(t, 0, m.unseenAll())
	assert.Empty(t, m.unseenSensitive())
	assert.Equal(t, "marked 2 file(s) as seen without viewing them", m.status)
	assert.False(t, m.Merge)
	assert.NotContains(t, ansi.Strip(m.View().Content), "A all seen", "hidden once nothing is locked")

	press(m, "A")
	assert.False(t, m.confirmSeenAll, "nothing left to mark")
	assert.Equal(t, "all files are marked as seen", m.status)

	press(m, "m")
	require.True(t, m.confirm)
	require.NotNil(t, press(m, "y"))
	assert.True(t, m.Merge)
}

func TestMergeFooterActionsFit80Columns(t *testing.T) {
	m := newModel(t)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 40})
	for _, focus := range []pane{paneCommits, paneFiles, paneDiff} {
		m.focus = focus
		lines := strings.Split(ansi.Strip(m.View().Content), "\n")
		footer := lines[len(lines)-1]
		assert.Contains(t, footer, "A all seen", "pane %d", focus)
		assert.Contains(t, footer, "m merge", "pane %d", focus)
	}
}

func TestMergeCancel(t *testing.T) {
	m := newModel(t)
	press(m, "space")
	press(m, "m")
	require.True(t, m.confirm)
	press(m, "n")
	assert.False(t, m.confirm)
	assert.False(t, m.Merge)

	cmd := press(m, "q")
	require.NotNil(t, cmd)
	assert.False(t, m.Merge)
}

func TestRendering(t *testing.T) {
	m := newModel(t)
	settle(m, m.selectFile(1)) // main.go

	frame := ansi.Strip(m.View().Content)
	assert.Contains(t, frame, "kastl · merge · main ← vm")
	assert.Contains(t, frame, "1 commit(s) · 2 file(s)")
	assert.Contains(t, frame, "Taskfile.yml")
	assert.Contains(t, frame, `println("hello kastl world")`)
	assert.Contains(t, frame, "merge locked")

	// Side-by-side shows old and new text on one row.
	press(m, "v")
	assert.True(t, m.split)
	var row string
	for _, line := range strings.Split(ansi.Strip(m.View().Content), "\n") {
		if strings.Contains(line, "hello world") {
			row = line
		}
	}
	assert.Contains(t, row, "hello kastl world", "old and new line on the same row")

	// Context and whitespace options reload the diff.
	press(m, "-")
	assert.Equal(t, defaultContext-3, m.opts.Context)
	press(m, "w")
	assert.True(t, m.opts.IgnoreWhitespace)

	// Commit selection switches to a single commit and back.
	m.focus = paneCommits
	press(m, "j")
	assert.Equal(t, 0, m.commit)
	press(m, "k")
	assert.Equal(t, -1, m.commit)

	// Help screen.
	press(m, "?")
	assert.Contains(t, ansi.Strip(m.View().Content), "Panels")
	press(m, "x")
	assert.False(t, m.help)
}

func TestKeyboardNavigation(t *testing.T) {
	m := newModel(t)

	// Numbered panels and arrows like lazygit.
	press(m, "1")
	assert.Equal(t, paneCommits, m.focus)
	press(m, "3")
	assert.Equal(t, paneDiff, m.focus)
	pressKey(m, tea.Key{Code: tea.KeyEscape})
	assert.Equal(t, paneFiles, m.focus, "esc in the diff goes back to the files")

	pressKey(m, tea.Key{Code: tea.KeyDown})
	assert.Equal(t, 1, m.file)
	pressKey(m, tea.Key{Code: tea.KeyUp})
	assert.Equal(t, 0, m.file)

	pressKey(m, tea.Key{Code: tea.KeyEnter})
	assert.Equal(t, paneDiff, m.focus, "enter opens the diff")
	pressKey(m, tea.Key{Code: tea.KeyLeft})
	assert.Equal(t, paneFiles, m.focus)
}

func TestMouse(t *testing.T) {
	m := newModel(t)
	l := m.layout()

	// Click on the second file selects it and focuses the files panel.
	click(m, l.files.x+3, l.files.y+1+1)
	assert.Equal(t, paneFiles, m.focus)
	assert.Equal(t, 1, m.file)

	// Click on the commit entry (row 1 = first commit) selects a single commit.
	click(m, l.commits.x+3, l.commits.y+1+1)
	assert.Equal(t, paneCommits, m.focus)
	assert.Equal(t, 0, m.commit)

	// Click into the diff focuses it; the wheel scrolls the panel under the pointer.
	click(m, l.diff.x+5, l.diff.y+3)
	assert.Equal(t, paneDiff, m.focus)
	m.Update(tea.MouseWheelMsg{X: l.files.x + 2, Y: l.files.y + 2, Button: tea.MouseWheelUp})
	assert.Equal(t, 0, m.file)

	// Footer buttons are clickable: find "split" in the rendered footer.
	var split button
	for _, b := range m.footerButtons() {
		if b.action == actSplit {
			split = b
		}
	}
	require.NotZero(t, split.x1)
	click(m, split.x0, m.height-1)
	assert.True(t, m.split)
}

func TestMergeDialogByMouse(t *testing.T) {
	m := newModel(t)
	press(m, "space") // Taskfile.yml (sensitive) seen.
	press(m, "m")
	require.True(t, m.confirm)

	_, buttons, row := m.confirmDialog()
	var merge button
	for _, b := range buttons {
		if b.action == actConfirm {
			merge = b
		}
	}
	require.NotZero(t, merge.x1)
	cmd := click(m, merge.x0+1, row)
	assert.True(t, m.Merge)
	assert.NotNil(t, cmd)
}

func TestEmbeddedExit(t *testing.T) {
	m := newModel(t)
	var exited, merged bool
	m.onExit = func(ok bool) tea.Cmd {
		exited, merged = true, ok
		return nil
	}
	press(m, "q")
	assert.True(t, exited)
	assert.False(t, merged)
}

// click sends a left mouse click and waits for background loads it started.
func click(m *MergeReview, x, y int) tea.Cmd {
	_, cmd := m.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	settle(m, cmd)
	return cmd
}

// pressKey sends a special key and waits for background loads it started.
func pressKey(m *MergeReview, k tea.Key) {
	_, cmd := m.Update(tea.KeyPressMsg(k))
	settle(m, cmd)
}

func TestUntrustedContentIsNeutralized(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Eve\x1b[2J", "GIT_AUTHOR_EMAIL=e@x",
			"GIT_COMMITTER_NAME=Eve", "GIT_COMMITTER_EMAIL=e@x")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	run("init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("base\n"), 0o644))
	run("add", ".")
	run("commit", "-q", "-m", "base")
	run("checkout", "-q", "-b", "vm")

	// Clipboard write, screen clear, cursor movement and Trojan Source in content, path and message.
	payload := "x := 1 \x1b]52;c;ZXZpbA==\x07\x1b[2J\x1b[1A \u202e}\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte(payload), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "evil\x1b[31m.txt"), []byte("y\n"), 0o644))
	run("add", ".")
	run("commit", "-q", "-m", "innocent\x1b]52;c;ZXZpbA==\x07")
	run("checkout", "-q", "main")

	m, err := NewMergeReview(review.Source{Dir: dir, Base: "HEAD", Head: "vm"}, "review")
	require.NoError(t, err)
	m.Update(tea.WindowSizeMsg{Width: 160, Height: 30})

	views := []string{}
	for i := range m.files {
		settle(m, m.selectFile(i))
		views = append(views, m.View().Content)
	}
	m.focus = paneCommits
	press(m, "j")
	views = append(views, m.View().Content)

	all := strings.Join(views, "\n")
	for _, raw := range []string{"\x1b]52", "\x1b[2J", "\x1b[1A", "\x07", "\u202e"} {
		assert.NotContains(t, all, raw, "raw control sequence %q reached the terminal", raw)
	}
	assert.Contains(t, ansi.Strip(all), "␛]52", "control sequences are shown as visible placeholders")
	assert.Contains(t, ansi.Strip(all), "⟨U+202E⟩", "bidi controls are made visible")
}

func TestSeenInCommitViewDoesNotUnlockMerge(t *testing.T) {
	m := newModel(t)

	// Mark the sensitive file as seen in the single commit view.
	m.focus = paneCommits
	press(m, "j")
	require.Equal(t, 0, m.commit)
	require.NotEmpty(t, m.files)
	require.Equal(t, "Taskfile.yml", m.files[0].Path)
	m.focus = paneFiles
	press(m, "space")
	assert.Contains(t, m.status, "all changes")
	assert.Equal(t, []string{"Taskfile.yml"}, m.unseenSensitive(), "partial views do not count")

	// Back in "all changes" the mark is not shown and the merge stays locked.
	m.focus = paneCommits
	press(m, "k")
	require.Equal(t, -1, m.commit)
	assert.False(t, m.isSeen("Taskfile.yml"))
	press(m, "m")
	assert.False(t, m.confirm)
}

func TestFilesErrorIsShown(t *testing.T) {
	m := newModel(t)
	m.focus = paneCommits
	_, cmd := m.Update(tea.KeyPressMsg(keyFor("j")))
	require.NotNil(t, cmd)
	assert.True(t, m.loadingFiles)
	assert.Contains(t, ansi.Strip(m.View().Content), "loading…")

	// A failing load reports its error instead of "no changes".
	m.Update(filesLoadedMsg{owner: m, gen: m.filesGen, err: errors.New("boom")})
	frame := ansi.Strip(m.View().Content)
	assert.Contains(t, frame, "boom")
	assert.NotContains(t, frame, "no changes")
}

func TestStaleDiffIsDropped(t *testing.T) {
	m := newModel(t)
	stale := m.selectFile(1)
	require.NotNil(t, stale)
	current := m.selectFile(0)
	require.NotNil(t, current)

	// The older request finishes last: its result must not replace the current diff.
	settle(m, current)
	want := m.diff
	settle(m, stale)
	assert.Equal(t, want, m.diff)
	assert.Equal(t, 0, m.file)
}

func TestStaleLoadOfClosedReviewIsDropped(t *testing.T) {
	closed := newModel(t)
	open := newModel(t)
	before := open.raw

	// The closed review had a request with the same generation in flight.
	open.Update(diffLoadedMsg{owner: closed, gen: open.diffGen, diff: &review.FileDiff{}})
	assert.Same(t, before, open.raw, "the result of another review is ignored")
	files := open.files
	open.Update(filesLoadedMsg{owner: closed, gen: open.filesGen, files: nil})
	assert.Equal(t, files, open.files)
}

func TestSeenNeedsShownDiff(t *testing.T) {
	tests := []struct {
		name string
		// prepare brings the model into the state in which space is pressed on Taskfile.yml.
		prepare    func(t *testing.T, m *MergeReview)
		wantSeen   bool
		wantStatus string
	}{
		{name: "shown", prepare: func(*testing.T, *MergeReview) {}, wantSeen: true},
		{
			name: "loading",
			prepare: func(t *testing.T, m *MergeReview) {
				m.Update(tea.KeyPressMsg(keyFor("w"))) // Reload without waiting for it.
				m.Update(tea.KeyPressMsg(keyFor("w")))
				require.True(t, m.loading)
			},
			wantStatus: "wait for the diff of Taskfile.yml to load",
		},
		{
			name: "load failed",
			prepare: func(t *testing.T, m *MergeReview) {
				m.Update(diffLoadedMsg{owner: m, gen: m.diffGen, err: errors.New("boom")})
			},
			wantStatus: "the diff of Taskfile.yml failed to load",
		},
		{
			name:       "ignoring whitespace",
			prepare:    func(_ *testing.T, m *MergeReview) { press(m, "w") },
			wantStatus: "not marked as seen while whitespace is ignored",
		},
		{
			name:       "less context",
			prepare:    func(_ *testing.T, m *MergeReview) { press(m, "-") },
			wantStatus: "with less than 3 context lines",
		},
		{
			name: "default view again",
			prepare: func(_ *testing.T, m *MergeReview) {
				press(m, "w")
				press(m, "-")
				press(m, "w")
				press(m, "+")
			},
			wantSeen: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newModel(t)
			require.Equal(t, "Taskfile.yml", m.files[m.file].Path)
			tt.prepare(t, m)

			m.Update(tea.KeyPressMsg(keyFor("space")))
			assert.Equal(t, tt.wantSeen, m.isSeen("Taskfile.yml"))
			assert.Contains(t, m.status, tt.wantStatus)
			if !tt.wantSeen {
				assert.Equal(t, []string{"Taskfile.yml"}, m.unseenSensitive(), "the merge stays locked")
			}
		})
	}
}

func TestHoldingSpaceMarksOnlyShownFiles(t *testing.T) {
	m := newModel(t)
	// Space marks Taskfile.yml and selects main.go, whose diff loads in the background.
	_, load := m.Update(tea.KeyPressMsg(keyFor("space")))
	require.NotNil(t, load)
	require.Equal(t, "main.go", m.files[m.file].Path)

	// The repeated space arrives before the diff: main.go is not marked.
	m.Update(tea.KeyPressMsg(keyFor("space")))
	assert.False(t, m.isSeen("main.go"))
	assert.Contains(t, m.status, "wait for the diff of main.go")

	settle(m, load)
	press(m, "space")
	assert.True(t, m.isSeen("main.go"))
}

func TestUnmarkSeenAlwaysWorks(t *testing.T) {
	m := newModel(t)
	press(m, "space")
	settle(m, m.selectFile(0))
	press(m, "w")
	require.True(t, m.isSeen("Taskfile.yml"))
	press(m, "space")
	assert.False(t, m.isSeen("Taskfile.yml"))
	assert.Equal(t, []string{"Taskfile.yml"}, m.unseenSensitive())
}

func TestTooLargeSensitiveDiffCannotBeMarked(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Ann", "GIT_AUTHOR_EMAIL=a@x",
			"GIT_COMMITTER_NAME=Ann", "GIT_COMMITTER_EMAIL=a@x")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	run("init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Makefile"), []byte("all:\n"), 0o644))
	run("add", ".")
	run("commit", "-q", "-m", "base")
	run("checkout", "-q", "-b", "vm")
	var big strings.Builder
	for i := range maxDiffLines + 100 {
		fmt.Fprintf(&big, "\techo %d\n", i)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Makefile"), []byte(big.String()), 0o644))
	run("commit", "-q", "-am", "grow")
	run("checkout", "-q", "main")

	m, err := NewMergeReview(review.Source{Dir: dir, Base: "HEAD", Head: "vm"}, "review")
	require.NoError(t, err)
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	require.True(t, m.diff.truncated)
	m.scroll = m.maxScroll()
	frame := ansi.Strip(m.View().Content)
	assert.Contains(t, frame, "diff too large")
	assert.Contains(t, frame, "⚠ diff cut")

	press(m, "space")
	assert.False(t, m.isSeen("Makefile"))
	assert.Contains(t, m.status, "'kastl diff'")
	assert.Contains(t, m.status, "'kastl merge --plain'")
	press(m, "m")
	assert.False(t, m.confirm, "the merge stays locked")
}
