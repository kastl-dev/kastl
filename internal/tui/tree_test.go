package tui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/review"
)

// rowNames returns "depth:name" of each row.
func rowNames(rows []treeRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = strings.Repeat(" ", r.depth) + r.node.name
	}
	return out
}

func TestBuildFileTree(t *testing.T) {
	paths := []string{
		"main.go",
		"internal/agent/init.go",
		"internal/agent/init_test.go",
		"internal/daemon/api.go",
		".kastl/config.yaml",
		"a/b/c/deep.txt",
		"Taskfile.yml",
	}
	root := buildFileTree(paths)

	rows := visibleRows(root, nil)
	assert.Equal(t, []string{
		".kastl",
		" config.yaml",
		"a/b/c", // Single-child directory chains are joined.
		" deep.txt",
		"internal",
		" agent",
		"  init.go",
		"  init_test.go",
		" daemon",
		"  api.go",
		"Taskfile.yml",
		"main.go",
	}, rowNames(rows), "directories first, then files, sorted by name")

	assert.Equal(t, []int{4, 5, 1, 2, 3, 6, 0}, root.files, "tree order of all files")
	assert.Equal(t, "a/b/c/", rows[2].node.dir, "a joined node keys the deepest directory")

	// Collapsed directories hide their subtree.
	rows = visibleRows(root, map[string]bool{"internal/": true, ".kastl/": true})
	assert.Equal(t, []string{".kastl", "a/b/c", " deep.txt", "internal", "Taskfile.yml", "main.go"}, rowNames(rows))

	// Ancestors of a file, outermost first; none for top-level files.
	var dirs []string
	for _, n := range root.ancestors(2) {
		dirs = append(dirs, n.dir)
	}
	assert.Equal(t, []string{"internal/", "internal/agent/"}, dirs)
	assert.Empty(t, root.ancestors(0))
	assert.Empty(t, root.ancestors(99), "unknown files have no ancestors")

	// Empty input.
	empty := buildFileTree(nil)
	assert.Empty(t, visibleRows(empty, nil))
	assert.Empty(t, empty.files)
}

// newTreeModel creates a review of a commit that changes nested files and a sensitive
// file in a subdirectory.
func newTreeModel(t *testing.T) *MergeReview {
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
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	run("init", "-q", "-b", "main")
	write("README", "base\n")
	run("add", ".")
	run("commit", "-q", "-m", "base")
	run("checkout", "-q", "-b", "vm")
	write("pkg/a/one.go", "package a\n")
	write("pkg/a/two.go", "package a\n")
	write("pkg/b/three.go", "package b\n")
	write("scripts/x/run.sh", "echo hi\n")
	write("zz.txt", "z\n")
	run("add", ".")
	run("commit", "-q", "-m", "vm work")
	run("checkout", "-q", "main")

	m, err := NewMergeReview(review.Source{Dir: dir, Base: "HEAD", Head: "vm"}, "review")
	require.NoError(t, err)
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	return m
}

// selectedPath returns the path of the shown file.
func selectedPath(m *MergeReview) string {
	return m.files[m.file].Path
}

func TestTreeNavigation(t *testing.T) {
	m := newTreeModel(t)
	require.Equal(t, []string{
		"pkg",
		" a",
		"  one.go",
		"  two.go",
		" b",
		"  three.go",
		"scripts/x",
		" run.sh",
		"zz.txt",
	}, rowNames(m.rows))

	// The first file in tree order is shown, the cursor is on it.
	assert.Equal(t, "pkg/a/one.go", selectedPath(m))
	assert.Equal(t, 2, m.row)
	frame := ansi.Strip(m.View().Content)
	assert.Contains(t, frame, "▾ pkg/")
	assert.Contains(t, frame, "▾ scripts/x/")

	// Up moves onto the directory: the diff keeps the file, enter collapses it.
	press(m, "k")
	assert.Equal(t, 1, m.row)
	assert.True(t, m.onDir())
	assert.Equal(t, "pkg/a/one.go", selectedPath(m))
	assert.Contains(t, ansi.Strip(m.viewFooter()), "enter collapse")
	pressKey(m, tea.Key{Code: tea.KeyEnter})
	assert.True(t, m.collapsed["pkg/a/"])
	assert.Equal(t, []string{"pkg", " a", " b", "  three.go", "scripts/x", " run.sh", "zz.txt"}, rowNames(m.rows))
	assert.Equal(t, 1, m.row, "the cursor stays on the directory")
	assert.Contains(t, ansi.Strip(m.View().Content), "▸ a/")
	assert.Contains(t, ansi.Strip(m.viewFooter()), "enter expand")

	// Right expands, left collapses; on a nested file left goes to the parent directory.
	pressKey(m, tea.Key{Code: tea.KeyRight})
	assert.False(t, m.collapsed["pkg/a/"])
	assert.Equal(t, paneFiles, m.focus, "right on a directory does not switch panels")
	pressKey(m, tea.Key{Code: tea.KeyLeft})
	assert.True(t, m.collapsed["pkg/a/"])
	press(m, "space")
	assert.False(t, m.collapsed["pkg/a/"], "space toggles directories too")
	press(m, "j")
	assert.Equal(t, "pkg/a/one.go", selectedPath(m))
	pressKey(m, tea.Key{Code: tea.KeyLeft})
	assert.Equal(t, 1, m.row, "left on a file goes to its directory")
	pressKey(m, tea.Key{Code: tea.KeyLeft})
	pressKey(m, tea.Key{Code: tea.KeyLeft})
	assert.Equal(t, 0, m.row, "left on a collapsed directory goes to its parent")
	assert.Equal(t, paneFiles, m.focus)
	pressKey(m, tea.Key{Code: tea.KeyLeft}) // Collapses pkg.
	pressKey(m, tea.Key{Code: tea.KeyLeft})
	assert.Equal(t, paneCommits, m.focus, "left at the top level switches panels")

	// Moving onto a file below collapsed directories selects it.
	press(m, "2")
	press(m, "j")
	assert.Equal(t, "scripts/x", m.rows[m.row].node.name)
	press(m, "j")
	assert.Equal(t, "scripts/x/run.sh", selectedPath(m))
}

func TestTreeSensitiveAndSeen(t *testing.T) {
	m := newTreeModel(t)
	l := m.layout()

	// Collapse scripts/x by mouse: the directory still shows the unseen sensitive file.
	click(m, l.files.x+3, l.files.y+1+6)
	require.True(t, m.collapsed["scripts/x/"])
	var dirLine string
	for _, line := range strings.Split(ansi.Strip(m.View().Content), "\n") {
		if strings.Contains(line, "scripts/x/") {
			dirLine = line
		}
	}
	assert.Contains(t, dirLine, "⚠ ▸ scripts/x/")
	assert.Contains(t, dirLine, "0/1")

	// Marking files as seen advances in tree order and expands collapsed directories.
	m.focus = paneFiles
	settle(m, m.selectFile(m.order[0]))
	for _, want := range []string{"pkg/a/two.go", "pkg/b/three.go", "scripts/x/run.sh"} {
		press(m, "space")
		assert.Equal(t, want, selectedPath(m))
	}
	assert.False(t, m.collapsed["scripts/x/"], "advancing into a collapsed directory expands it")
	assert.Equal(t, "run.sh", m.rows[m.row].node.name)

	press(m, "space")
	assert.Empty(t, m.unseenSensitive())
	for _, line := range strings.Split(ansi.Strip(m.View().Content), "\n") {
		if strings.Contains(line, "scripts/x/") {
			dirLine = line
		}
	}
	assert.Contains(t, dirLine, "✓ ▾ scripts/x/")
	assert.Contains(t, dirLine, "1/1")

	// n past the last hunk follows tree order as well.
	m.focus = paneDiff
	settle(m, m.selectFile(m.order[0]))
	press(m, "n")
	assert.Equal(t, "pkg/a/two.go", selectedPath(m))
}

func TestTreeKeptAcrossCommits(t *testing.T) {
	m := newTreeModel(t)
	m.collapsed["pkg/b/"] = true

	m.focus = paneCommits
	press(m, "j")
	require.Equal(t, 0, m.commit)
	assert.NotEmpty(t, m.rows)
	assert.Equal(t, "pkg/a/one.go", selectedPath(m))
	assert.True(t, m.collapsed["pkg/b/"], "collapsed directories survive switching commits")
	press(m, "k")
	assert.True(t, m.collapsed["pkg/b/"])
}

// syntheticReview returns a review of n generated files without a repository; diffs are
// not loaded.
func syntheticReview(n int) *MergeReview {
	files := make([]review.File, n)
	for i := range files {
		files[i] = review.File{Path: fmt.Sprintf("d%03d/sub/f%05d.go", i%500, i), Status: "A", Added: 1}
	}
	files[n-1].Sensitive = []string{"script"}
	m := &MergeReview{
		pal: defaultPalette(), commit: -1, allFiles: files,
		seen: map[string]bool{}, collapsed: map[string]bool{}, focus: paneFiles,
	}
	m.setFiles(files)
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	return m
}

func TestTreeScrollsLargeLists(t *testing.T) {
	m := syntheticReview(2000)
	require.Len(t, m.rows, 500+2000, "500 joined directories and their files")

	// Select the last file: the list scrolls and only visible rows are rendered.
	_ = m.selectFile(m.order[len(m.order)-1]) // The diff load is not run.
	m.syncOffsets()
	require.Positive(t, m.fileOffset)
	files := ansi.Strip(m.viewFiles(m.layout().files))
	assert.Contains(t, files, "f01999.go")
	assert.NotContains(t, files, "f00000.go")
	frame := ansi.Strip(m.View().Content)
	assert.Contains(t, frame, "⚠ ▾ d499/sub/", "the directory of the unseen sensitive file")

	// A click maps the screen row through the scroll offset.
	l := m.layout()
	click(m, l.files.x+3, l.files.y+1)
	assert.Equal(t, m.fileOffset, m.row)
}

func TestHelpFits(t *testing.T) {
	for _, line := range helpLines() {
		assert.LessOrEqual(t, ansi.StringWidth(line), 82, "help line %q is cut off", line)
	}
}

func BenchmarkTreeRender(b *testing.B) {
	m := syntheticReview(20000)
	for b.Loop() {
		_ = m.View()
	}
}

// newStatusModel creates a review of a commit that modifies, adds, deletes and renames a file.
func newStatusModel(t *testing.T) *MergeReview {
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
	write("changed.txt", "old\n")
	write("gone.txt", "bye\n")
	write("moved.txt", "a\nb\nc\nd\ne\n")
	run("add", ".")
	run("commit", "-q", "-m", "base")
	run("checkout", "-q", "-b", "vm")
	write("changed.txt", "new\n")
	write("fresh.txt", "hi\n")
	run("rm", "-q", "gone.txt")
	run("mv", "moved.txt", "renamed.txt")
	run("add", ".")
	run("commit", "-q", "-m", "vm work")
	run("checkout", "-q", "main")

	m, err := NewMergeReview(review.Source{Dir: dir, Base: "HEAD", Head: "vm"}, "review")
	require.NoError(t, err)
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	return m
}

func TestFileStatusIsShown(t *testing.T) {
	m := newStatusModel(t)
	files := ansi.Strip(m.viewFiles(m.layout().files))
	for _, want := range []string{"M changed.txt", "A fresh.txt", "D gone.txt", "R renamed.txt"} {
		assert.Contains(t, files, want)
	}

	header := map[string]string{
		"changed.txt": "modified · +1 −1",
		"fresh.txt":   "new file · +1 −0",
		"gone.txt":    "deleted · +0 −1",
		"renamed.txt": "renamed from moved.txt · +0 −0",
	}
	for i, f := range m.files {
		settle(m, m.selectFile(i))
		assert.Contains(t, ansi.Strip(m.fileInfo(f)), header[f.Path], f.Path)
	}
}

func TestSelectionHighlightSpansStyledParts(t *testing.T) {
	pal := defaultPalette()
	item := lipgloss.NewStyle().Foreground(pal.ok).Render("A") + " name " + lipgloss.NewStyle().Foreground(pal.dim).Render("+1")
	lines := renderList([]string{item}, 0, 0, 1, 20, true, pal)
	require.Len(t, lines, 1)
	highlight := ansi.Style{}.Bold().BackgroundColor(pal.selFocusBg).String()
	parts := strings.Split(lines[0], "\x1b[m")
	for _, part := range parts[1 : len(parts)-1] {
		assert.True(t, strings.HasPrefix(part, highlight), "highlight is applied again after a reset: %q", part)
	}
	assert.Equal(t, "A name +1           ", ansi.Strip(lines[0]))
}

func TestFileStatusNarrowPanel(t *testing.T) {
	m := newStatusModel(t)
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 20})
	for _, line := range strings.Split(m.viewFiles(m.layout().files), "\n") {
		assert.Equal(t, m.layout().files.w, ansi.StringWidth(line), "row keeps the panel width: %q", ansi.Strip(line))
	}
}
