package tui

import (
	"context"
	"fmt"
	"image/color"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/kastl-dev/kastl/internal/review"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

const (
	// loadTimeout bounds a single git invocation of the UI.
	loadTimeout = 30 * time.Second
	// defaultContext is the initial number of diff context lines.
	defaultContext = 3
	// wheelStep is the number of diff lines scrolled per mouse wheel tick.
	wheelStep = 3
)

// pane identifies the focused panel.
type pane int

const (
	paneCommits pane = iota
	paneFiles
	paneDiff
)

// Actions triggered by keys, footer buttons and dialogs.
const (
	actSeen      = "seen"
	actSplit     = "split"
	actWS        = "whitespace"
	actMore      = "more-context"
	actLess      = "less-context"
	actNextHunk  = "next-hunk"
	actPrevHunk  = "prev-hunk"
	actMerge     = "merge"
	actConfirm   = "confirm"
	actCancel    = "cancel"
	actHelp      = "help"
	actQuit      = "quit"
	actBack      = "back"
	actOpenDiff  = "open-diff"
	actFocus1    = "focus-commits"
	actFocus2    = "focus-files"
	actFocus3    = "focus-diff"
	actPageDown  = "page-down"
	actPageUp    = "page-up"
	actTop       = "top"
	actBottom    = "bottom"
	actNextFocus = "next-pane"
	actPrevFocus = "prev-pane"
	actFold      = "fold"
	actSeenAll   = "seen-all"
)

// MergeReview is the interactive review of VM commits before merging them.
// Navigation follows lazygit: numbered panels, arrows, Enter/Esc, single-letter
// actions with a context-dependent key bar, and full mouse support.
// After Run, Merge reports whether the user confirmed the merge.
type MergeReview struct {
	src   review.Source
	title string
	pal   palette

	commits []review.Commit
	// commit is the selected commit index; -1 shows all changes.
	commit int
	// allFiles are the files of the complete range (merge gate).
	allFiles []review.File
	files    []review.File
	// file is the index of the shown file in files.
	file int
	// tree is the directory tree of files; order lists the file indexes in tree order.
	tree  *treeNode
	order []int
	// rows are the visible tree rows, row is the cursor. The cursor may rest on a
	// directory while the diff still shows file.
	rows []treeRow
	row  int
	// collapsed holds the collapsed directories by path; kept across commits.
	collapsed map[string]bool
	// filesErr is the error of loading the files of the selected commit.
	filesErr error
	// loadingFiles is true while the files of the selected commit are loaded.
	loadingFiles bool
	// filesGen identifies the latest files request; older results are dropped.
	filesGen int
	// seen marks reviewed files by seenKey(commit, path). Only marks made in the
	// "all changes" view (commit "") count for the merge gate: a single commit shows
	// only part of a file's change.
	seen map[string]bool

	opts  review.Options
	split bool

	// raw is the loaded diff of the selected file; diff is its rendering for renderedFor.
	raw         *review.FileDiff
	diff        renderedDiff
	renderedFor renderKey
	// loading is true while the diff is loaded; diffGen identifies the latest request.
	loading bool
	diffGen int
	scroll  int
	err     error

	focus   pane
	width   int
	height  int
	help    bool
	confirm bool
	// confirmSeenAll is true while the dialog asks to mark all files as seen unviewed.
	confirmSeenAll bool
	status         string

	// First visible list entries (fileOffset counts tree rows); kept in sync by Update for
	// rendering and mouse hit tests.
	commitOffset int
	fileOffset   int

	// onExit is set when the review is embedded in another view; it replaces tea.Quit.
	onExit func(merged bool) tea.Cmd

	// Merge is true if the user confirmed the merge.
	Merge bool
}

// renderKey identifies the parameters a diff was rendered with.
type renderKey struct {
	width int
	split bool
}

// Messages of asynchronous loads in the review.
type (
	diffLoadedMsg struct {
		// owner is the review that requested the result: another review opened after
		// it was closed starts its generations at 0 again.
		owner *MergeReview
		gen   int
		diff  *review.FileDiff
		err   error
	}
	filesLoadedMsg struct {
		owner *MergeReview // See diffLoadedMsg.
		gen   int
		files []review.File
		err   error
	}
)

// seenKey returns the key of a file in the seen map; commit is "" for all changes.
func seenKey(commit, path string) string {
	return commit + "\x00" + path
}

// NewMergeReview loads the commits, files and the diff of the first file of src.
// Later diffs load in the background.
func NewMergeReview(src review.Source, title string) (*MergeReview, error) {
	ctx, cancel := context.WithTimeout(context.Background(), loadTimeout)
	defer cancel()

	commits, err := src.Commits(ctx)
	if err != nil {
		return nil, err
	}
	files, err := src.Files(ctx, "")
	if err != nil {
		return nil, err
	}

	m := &MergeReview{
		src: src, title: title, pal: defaultPalette(),
		commits: commits, commit: -1,
		allFiles:  files,
		seen:      make(map[string]bool),
		collapsed: make(map[string]bool),
		opts:      review.Options{Context: defaultContext},
		focus:     paneFiles,
	}
	m.setFiles(files)
	if len(files) > 0 {
		m.raw, err = src.Diff(ctx, "", files[m.file], m.opts)
		if err != nil {
			m.err = err
		}
	}
	return m, nil
}

// Init implements tea.Model.
func (m *MergeReview) Init() tea.Cmd { return nil }

// exit ends the review: quit the program, or return to the embedding view.
func (m *MergeReview) exit() tea.Cmd {
	if m.onExit != nil {
		return m.onExit(m.Merge)
	}
	return tea.Quit
}

// Update implements tea.Model.
func (m *MergeReview) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	cmd := m.update(msg)
	m.syncOffsets()
	return m, cmd
}

// update handles a message and returns the follow-up command.
func (m *MergeReview) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.renderCurrent()
	case diffLoadedMsg:
		if msg.owner != m || msg.gen != m.diffGen {
			return nil // Superseded by a newer request.
		}
		m.loading, m.raw, m.err = false, msg.diff, msg.err
		m.renderCurrent()
	case filesLoadedMsg:
		if msg.owner != m || msg.gen != m.filesGen {
			return nil // Superseded by a newer request.
		}
		m.loadingFiles, m.filesErr = false, msg.err
		m.setFiles(msg.files)
		return m.reloadDiff()
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			return m.click(msg.X, msg.Y)
		}
	case tea.MouseWheelMsg:
		switch msg.Button {
		case tea.MouseWheelUp:
			return m.wheel(msg.X, msg.Y, -1)
		case tea.MouseWheelDown:
			return m.wheel(msg.X, msg.Y, 1)
		}
	case tea.KeyPressMsg:
		return m.handleKey(msg.String())
	}
	return nil
}

// syncOffsets scrolls the lists so that the selected entries are visible.
func (m *MergeReview) syncOffsets() {
	l := m.layout()
	m.commitOffset = listWindow(m.commit+1, m.commitOffset, len(m.commits)+1, l.commits.h-2)
	m.fileOffset = listWindow(m.row, m.fileOffset, len(m.rows), l.files.h-2)
}

// mergeKeys maps keys to actions (arrows are handled separately as movement).
func mergeKeys() map[string]string {
	return map[string]string{
		"q": actQuit, "ctrl+c": actQuit, "?": actHelp, "esc": actBack,
		"1": actFocus1, "2": actFocus2, "3": actFocus3,
		"tab": actNextFocus, "shift+tab": actPrevFocus,
		"right": actNextFocus, "l": actNextFocus, "left": actPrevFocus, "h": actPrevFocus,
		"enter": actOpenDiff, "space": actSeen, " ": actSeen,
		"v": actSplit, "w": actWS, "+": actMore, "=": actMore, "-": actLess,
		"n": actNextHunk, "N": actPrevHunk, "m": actMerge, "A": actSeenAll,
		"pgdown": actPageDown, "ctrl+d": actPageDown, "pgup": actPageUp, "ctrl+u": actPageUp,
		"home": actTop, "g": actTop, "end": actBottom, "G": actBottom,
	}
}

// handleKey maps a key to an action.
func (m *MergeReview) handleKey(key string) tea.Cmd {
	if m.confirm || m.confirmSeenAll {
		switch key {
		case "y", "Y": // Not enter: it opens files in the review, a stray one must not confirm.
			return m.do(actConfirm)
		default:
			return m.do(actCancel)
		}
	}
	if m.help {
		m.help = false
		return nil
	}

	switch key {
	case "down", "j":
		return m.move(1)
	case "up", "k":
		return m.move(-1)
	case "left", "h":
		if m.focus == paneFiles && m.treeLeft() {
			return nil
		}
	case "right", "l":
		if m.focus == paneFiles && m.treeRight() {
			return nil
		}
	}
	if action, ok := mergeKeys()[key]; ok {
		return m.do(action)
	}
	return nil
}

// do executes an action (shared by keys, buttons and mouse).
func (m *MergeReview) do(action string) tea.Cmd {
	m.status = ""
	switch action {
	case actQuit:
		return m.exit()
	case actBack:
		if m.focus == paneDiff {
			m.focus = paneFiles
			return nil
		}
		return m.exit()
	case actHelp:
		m.help = true
	case actFocus1:
		m.focus = paneCommits
	case actFocus2:
		m.focus = paneFiles
	case actFocus3:
		m.focus = paneDiff
	case actNextFocus:
		m.focus = min(m.focus+1, paneDiff)
	case actPrevFocus:
		m.focus = max(m.focus-1, paneCommits)
	case actOpenDiff:
		switch {
		case m.focus == paneCommits:
			m.focus = paneFiles
		case m.onDir():
			m.toggleDir()
		default:
			m.focus = paneDiff
		}
	case actSeen:
		if m.onDir() {
			m.toggleDir()
			return nil
		}
		return m.toggleSeen()
	case actFold:
		m.toggleDir()
	case actSplit:
		m.split = !m.split
		m.renderCurrent()
	case actWS:
		m.opts.IgnoreWhitespace = !m.opts.IgnoreWhitespace
		return m.reloadDiff()
	case actMore:
		m.opts.Context = min(m.opts.Context+3, 1000)
		return m.reloadDiff()
	case actLess:
		m.opts.Context = max(m.opts.Context-3, 0)
		return m.reloadDiff()
	case actNextHunk:
		return m.jumpHunk(1)
	case actPrevHunk:
		m.jumpHunk(-1)
	case actPageDown:
		m.scrollBy(m.diffHeight() / 2)
	case actPageUp:
		m.scrollBy(-m.diffHeight() / 2)
	case actTop:
		m.scroll = 0
	case actBottom:
		m.scroll = m.maxScroll()
	case actMerge:
		m.requestMerge()
	case actSeenAll:
		m.requestSeenAll()
	case actConfirm:
		if m.confirmSeenAll {
			m.confirmSeenAll = false
			m.markAllSeen()
			return nil
		}
		m.confirm = false
		m.Merge = true
		return m.exit()
	case actCancel:
		if m.confirmSeenAll {
			m.confirmSeenAll = false
			m.status = "nothing marked"
			return nil
		}
		m.confirm = false
		m.status = "merge cancelled"
	}
	return nil
}

// move moves the cursor of the focused panel.
func (m *MergeReview) move(delta int) tea.Cmd {
	switch m.focus {
	case paneCommits:
		return m.selectCommit(m.commit + delta)
	case paneFiles:
		return m.moveRow(delta)
	default:
		m.scrollBy(delta)
		return nil
	}
}

// click handles a left mouse click at (x, y).
func (m *MergeReview) click(x, y int) tea.Cmd {
	if m.confirm || m.confirmSeenAll {
		_, buttons, row := m.activeDialog()
		if y == row {
			if action := hitButton(buttons, x); action != "" {
				return m.do(action)
			}
		}
		return nil
	}
	if m.help {
		m.help = false
		return nil
	}
	if y == m.height-1 {
		if action := hitButton(m.footerButtons(), x); action != "" {
			return m.do(action)
		}
		return nil
	}

	l := m.layout()
	switch {
	case l.commits.contains(x, y):
		m.focus = paneCommits
		if row := l.commits.innerRow(y); row >= 0 {
			return m.selectCommit(m.commitOffset + row - 1)
		}
	case l.files.contains(x, y):
		m.focus = paneFiles
		if row := l.files.innerRow(y); row >= 0 && m.fileOffset+row < len(m.rows) {
			m.row = m.fileOffset + row
			if m.onDir() {
				m.toggleDir()
				return nil
			}
			return m.selectFile(m.rows[m.row].node.file)
		}
	case l.diff.contains(x, y):
		m.focus = paneDiff
	}
	return nil
}

// wheel scrolls the panel under the mouse.
func (m *MergeReview) wheel(x, y, dir int) tea.Cmd {
	l := m.layout()
	switch {
	case l.commits.contains(x, y):
		return m.selectCommit(m.commit + dir)
	case l.files.contains(x, y):
		return m.moveRow(dir)
	default:
		m.scrollBy(dir * wheelStep)
		return nil
	}
}

// selectCommit selects a commit (-1 = all changes) and loads its files in the background.
func (m *MergeReview) selectCommit(i int) tea.Cmd {
	i = max(min(i, len(m.commits)-1), -1)
	if i == m.commit {
		return nil
	}
	m.commit = i
	m.filesGen++ // Drops results of a pending request for another commit.
	m.filesErr = nil

	if i < 0 {
		m.setFiles(m.allFiles)
		m.loadingFiles = false
		return m.reloadDiff()
	}

	m.setFiles(nil)
	m.loadingFiles = true
	m.resetDiff()
	gen, src, hash := m.filesGen, m.src, m.commits[i].Hash
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), loadTimeout)
		defer cancel()
		files, err := src.Files(ctx, hash)
		return filesLoadedMsg{owner: m, gen: gen, files: files, err: err}
	}
}

// selectFile selects a file, expands its directories, moves the cursor to it and loads
// its diff in the background.
func (m *MergeReview) selectFile(i int) tea.Cmd {
	if len(m.files) == 0 {
		return nil
	}
	i = max(min(i, len(m.files)-1), 0)
	m.reveal(i)
	if i == m.file {
		return nil
	}
	m.file = i
	return m.reloadDiff()
}

// setFiles replaces the file list, rebuilds the tree and selects the first file in tree
// order. It does not load the diff.
func (m *MergeReview) setFiles(files []review.File) {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	m.files = files
	m.tree = buildFileTree(paths)
	m.order = m.tree.files
	m.file, m.row = 0, 0
	if len(m.order) > 0 {
		m.file = m.order[0]
	}
	m.reveal(m.file)
}

// reveal expands the directories of a file and moves the cursor to it.
func (m *MergeReview) reveal(file int) {
	for _, dir := range m.tree.ancestors(file) {
		delete(m.collapsed, dir.dir)
	}
	m.rows = visibleRows(m.tree, m.collapsed)
	for i, r := range m.rows {
		if r.node.file == file {
			m.row = i
			return
		}
	}
}

// nextFile returns the file after file in tree order.
func (m *MergeReview) nextFile(file int) (int, bool) {
	pos := slices.Index(m.order, file)
	if pos < 0 || pos+1 >= len(m.order) {
		return 0, false
	}
	return m.order[pos+1], true
}

// moveRow moves the tree cursor; landing on a file selects it.
func (m *MergeReview) moveRow(delta int) tea.Cmd {
	if len(m.rows) == 0 {
		return nil
	}
	m.row = max(min(m.row+delta, len(m.rows)-1), 0)
	if m.rows[m.row].node.isDir() {
		return nil
	}
	return m.selectFile(m.rows[m.row].node.file)
}

// onDir reports whether the files panel is focused and its cursor rests on a directory.
func (m *MergeReview) onDir() bool {
	return m.focus == paneFiles && m.row < len(m.rows) && m.rows[m.row].node.isDir()
}

// toggleDir collapses or expands the directory under the cursor. Rows above the
// cursor do not change, so the cursor stays on the directory.
func (m *MergeReview) toggleDir() {
	if !m.onDir() {
		return
	}
	dir := m.rows[m.row].node.dir
	if m.collapsed[dir] {
		delete(m.collapsed, dir)
	} else {
		m.collapsed[dir] = true
	}
	m.rows = visibleRows(m.tree, m.collapsed)
}

// treeLeft collapses the directory under the cursor or moves to the parent directory.
// It reports false at the top level, where left switches panels.
func (m *MergeReview) treeLeft() bool {
	if len(m.rows) == 0 {
		return false
	}
	r := m.rows[m.row]
	if r.node.isDir() && !m.collapsed[r.node.dir] {
		m.toggleDir()
		return true
	}
	for i := m.row - 1; i >= 0 && r.depth > 0; i-- {
		if m.rows[i].depth == r.depth-1 {
			m.row = i
			return true
		}
	}
	return false
}

// treeRight expands the collapsed directory under the cursor. It reports false
// otherwise, where right switches panels.
func (m *MergeReview) treeRight() bool {
	if !m.onDir() || !m.collapsed[m.rows[m.row].node.dir] {
		return false
	}
	m.toggleDir()
	return true
}

// commitHash returns the selected commit hash or "" for all changes.
func (m *MergeReview) commitHash() string {
	if m.commit < 0 {
		return ""
	}
	return m.commits[m.commit].Hash
}

// resetDiff clears the shown diff and drops results of pending diff requests.
func (m *MergeReview) resetDiff() {
	m.diffGen++
	m.scroll, m.err, m.loading = 0, nil, false
	m.raw, m.diff, m.renderedFor = nil, renderedDiff{}, renderKey{}
}

// reloadDiff loads the diff of the selected file in the background, so large diffs
// or slow repositories never block the UI.
func (m *MergeReview) reloadDiff() tea.Cmd {
	m.resetDiff()
	if len(m.files) == 0 {
		return nil
	}

	m.loading = true
	gen, src, commit, f, opts := m.diffGen, m.src, m.commitHash(), m.files[m.file], m.opts
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), loadTimeout)
		defer cancel()
		d, err := src.Diff(ctx, commit, f, opts)
		return diffLoadedMsg{owner: m, gen: gen, diff: d, err: err}
	}
}

// renderCurrent renders the loaded diff for the current width and layout. Rendering
// (syntax highlighting) is skipped if nothing changed, e.g. on a resize to the same width.
func (m *MergeReview) renderCurrent() {
	if m.raw == nil || m.width == 0 || len(m.files) == 0 {
		return
	}
	key := renderKey{width: m.layout().diff.w - 2, split: m.split}
	if key == m.renderedFor {
		return
	}
	m.diff = renderDiff(m.files[m.file], m.raw, m.split, key.width, m.pal)
	m.renderedFor = key
	m.scroll = min(m.scroll, m.maxScroll())
}

// maxScroll is the largest scroll offset of the diff.
func (m *MergeReview) maxScroll() int {
	return max(len(m.diff.lines)-m.diffHeight(), 0)
}

// scrollBy scrolls the diff.
func (m *MergeReview) scrollBy(delta int) {
	m.scroll = max(min(m.scroll+delta, m.maxScroll()), 0)
}

// jumpHunk scrolls to the next (dir > 0) or previous hunk; past the last hunk
// it opens the next file.
func (m *MergeReview) jumpHunk(dir int) tea.Cmd {
	if dir > 0 {
		for _, h := range m.diff.hunks {
			if h > m.scroll && m.scroll < m.maxScroll() {
				m.scroll = min(h, m.maxScroll())
				return nil
			}
		}
		if next, ok := m.nextFile(m.file); ok {
			return m.selectFile(next)
		}
		return nil
	}
	for i := len(m.diff.hunks) - 1; i >= 0; i-- {
		if m.diff.hunks[i] < m.scroll {
			m.scroll = m.diff.hunks[i]
			return nil
		}
	}
	return nil
}

// isSeen reports whether the file is marked as reviewed in the current view.
func (m *MergeReview) isSeen(path string) bool {
	return m.seen[seenKey(m.commitHash(), path)]
}

// toggleSeen marks the selected file as reviewed (or unmarks it) and advances.
func (m *MergeReview) toggleSeen() tea.Cmd {
	if len(m.files) == 0 {
		return nil
	}
	f := m.files[m.file]
	key := seenKey(m.commitHash(), f.Path)
	if m.seen[key] {
		delete(m.seen, key) // Unmarking needs no diff.
		return nil
	}
	if refusal := m.seenRefusal(f); refusal != "" {
		m.status = refusal
		return nil
	}
	m.seen[key] = true
	if m.commit >= 0 && f.IsSensitive() {
		m.status = "seen in this commit – the merge gate counts files seen in 'all changes'"
	}
	if next, ok := m.nextFile(m.file); ok {
		return m.selectFile(next)
	}
	return nil
}

// seenRefusal explains why the selected file f cannot be marked as seen, "" if it can.
// A file is only marked after its diff was shown completely: not while it loads (holding
// space would otherwise mark files nobody saw) or after it failed. A ⚠ file additionally
// needs the whole diff within the rendering limits and the default view: ignoring
// whitespace or less context hides changes that matter in Makefiles, YAML or Python.
func (m *MergeReview) seenRefusal(f review.File) string {
	path := termsafe.Line(f.Path)
	switch {
	case m.loading:
		return "wait for the diff of " + path + " to load"
	case m.err != nil:
		return "the diff of " + path + " failed to load – it cannot be marked as seen"
	case m.raw == nil || m.renderedFor == (renderKey{}):
		return "wait for the diff of " + path + " to be shown"
	case !f.IsSensitive():
		return ""
	case m.diff.truncated:
		return "⚠ " + path + " is too large to review here – review it with 'kastl diff', then merge with 'kastl merge --plain'"
	case m.opts.IgnoreWhitespace:
		return "⚠ files are not marked as seen while whitespace is ignored – press w to show it"
	case m.opts.Context < defaultContext:
		return fmt.Sprintf("⚠ files are not marked as seen with less than %d context lines – press + for more", defaultContext)
	}
	return ""
}

// unseenSensitive returns sensitive files of the complete range not yet reviewed in the
// "all changes" view.
func (m *MergeReview) unseenSensitive() []string {
	var out []string
	for _, f := range m.allFiles {
		if f.IsSensitive() && !m.seen[seenKey("", f.Path)] {
			out = append(out, f.Path)
		}
	}
	return out
}

// requestMerge asks for confirmation if all sensitive files have been reviewed.
func (m *MergeReview) requestMerge() {
	unseen := m.unseenSensitive()
	if len(unseen) > 0 {
		m.status = fmt.Sprintf("review %d sensitive file(s) first – mark them as seen with space (A: all at once)", len(unseen))
		return
	}
	m.confirm = true
}

// unseenAll returns the number of files of the complete range not yet marked as seen in
// the "all changes" view.
func (m *MergeReview) unseenAll() int {
	count := 0
	for _, f := range m.allFiles {
		if !m.seen[seenKey("", f.Path)] {
			count++
		}
	}
	return count
}

// requestSeenAll asks for confirmation before marking every file as seen without viewing it.
func (m *MergeReview) requestSeenAll() {
	if m.unseenAll() == 0 {
		m.status = "all files are marked as seen"
		return
	}
	m.confirmSeenAll = true
}

// markAllSeen marks every file of the complete range as seen in the "all changes" view,
// which unlocks the merge. Only called after the user confirmed it: the files were not
// necessarily viewed.
func (m *MergeReview) markAllSeen() {
	count := 0
	for _, f := range m.allFiles {
		key := seenKey("", f.Path)
		if !m.seen[key] {
			m.seen[key] = true
			count++
		}
	}
	m.status = fmt.Sprintf("marked %d file(s) as seen without viewing them", count)
}

// mergeLayout holds the panel rectangles.
type mergeLayout struct {
	commits, files, diff rect
}

// layout computes the panel rectangles for the current size.
func (m *MergeReview) layout() mergeLayout {
	bodyY, bodyH := 1, max(m.height-2, 6)
	leftW := min(max(m.width/3, 30), 60)
	commitsH := min(len(m.commits)+3, max(bodyH/3, 5))
	return mergeLayout{
		commits: rect{x: 0, y: bodyY, w: leftW, h: commitsH},
		files:   rect{x: 0, y: bodyY + commitsH, w: leftW, h: bodyH - commitsH},
		diff:    rect{x: leftW, y: bodyY, w: max(m.width-leftW, 20), h: bodyH},
	}
}

// diffHeight is the number of diff lines visible in the diff panel
// (box borders and the two file info lines excluded).
func (m *MergeReview) diffHeight() int {
	return max(m.layout().diff.h-4, 1)
}

// View implements tea.Model.
func (m *MergeReview) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	return v
}

// render returns the frame content.
func (m *MergeReview) render() string {
	if m.width == 0 {
		return "loading…"
	}
	l := m.layout()

	var body string
	switch {
	case m.help:
		body = lipgloss.Place(m.width, m.height-2, lipgloss.Center, lipgloss.Center,
			drawBox("Keys", true, min(m.width-2, 84), min(m.height-2, 24), helpLines(), m.pal))
	case m.confirm || m.confirmSeenAll:
		body, _, _ = m.activeDialog()
	default:
		left := lipgloss.JoinVertical(lipgloss.Left, m.viewCommits(l.commits), m.viewFiles(l.files))
		body = lipgloss.JoinHorizontal(lipgloss.Top, left, m.viewDiff(l.diff))
	}
	return lipgloss.JoinVertical(lipgloss.Left, m.viewHeader(), body, m.viewFooter())
}

// activeDialog renders the open confirmation dialog and returns it with its buttons and their row.
func (m *MergeReview) activeDialog() (string, []button, int) {
	if m.confirmSeenAll {
		return m.seenAllDialog()
	}
	return m.confirmDialog()
}

// seenAllDialog renders the confirmation to mark all files as seen without viewing them.
func (m *MergeReview) seenAllDialog() (string, []button, int) {
	lines := []string{fmt.Sprintf("Mark all %d unseen file(s) as seen without viewing them?", m.unseenAll())}
	if unseen := len(m.unseenSensitive()); unseen > 0 {
		lines = append(lines, fmt.Sprintf("⚠ %d of them run or are evaluated on the host.", unseen))
	}
	return dialog("Mark all as seen", lines,
		[]button{{key: "y", label: "Mark all", action: actConfirm}, {key: "n", label: "Cancel", action: actCancel}},
		m.width, m.height-2, 1, m.pal)
}

// confirmDialog renders the merge confirmation and returns it with its buttons and their row.
func (m *MergeReview) confirmDialog() (string, []button, int) {
	head := m.src.Head
	if len(head) > 12 {
		head = head[:12]
	}
	return dialog("Merge",
		[]string{
			fmt.Sprintf("Fast-forward to %s?", termsafe.Line(head)),
			fmt.Sprintf("%d commit(s), %d file(s)", len(m.commits), len(m.allFiles)),
		},
		[]button{{key: "y", label: "Merge", action: actConfirm}, {key: "n", label: "Cancel", action: actCancel}},
		m.width, m.height-2, 1, m.pal)
}

// viewHeader renders the title, totals and merge gate state.
func (m *MergeReview) viewHeader() string {
	added, deleted := 0, 0
	for _, f := range m.allFiles {
		added += f.Added
		deleted += f.Deleted
	}
	title := " " + brandMark(m.pal) + lipgloss.NewStyle().Bold(true).Foreground(m.pal.text).Render(" · "+termsafe.Line(m.title))
	stats := lipgloss.NewStyle().Foreground(m.pal.dim).Render(fmt.Sprintf("  %d commit(s) · %d file(s) · ", len(m.commits), len(m.allFiles)))
	plus := lipgloss.NewStyle().Foreground(m.pal.ok).Render(fmt.Sprintf("+%d", added))
	minus := lipgloss.NewStyle().Foreground(m.pal.alert).Render(fmt.Sprintf(" −%d", deleted))

	var gate string
	switch unseen := m.unseenSensitive(); {
	case m.status != "":
		gate = lipgloss.NewStyle().Foreground(m.pal.warn).Render(m.status)
	case len(unseen) > 0:
		gate = lipgloss.NewStyle().Foreground(m.pal.warn).Render(fmt.Sprintf("⚠ %d sensitive file(s) to review – merge locked", len(unseen)))
	default:
		gate = lipgloss.NewStyle().Foreground(m.pal.ok).Render("✓ ready to merge (m)")
	}

	left := title + stats + plus + minus
	pad := max(m.width-lipgloss.Width(left)-lipgloss.Width(gate)-1, 1)
	return ansi.Truncate(left+strings.Repeat(" ", pad)+gate, m.width, "…")
}

// viewCommits renders panel [1].
func (m *MergeReview) viewCommits(r rect) string {
	items := []string{fmt.Sprintf(" all changes (%d)", len(m.commits))}
	for _, c := range m.commits {
		items = append(items, " "+lipgloss.NewStyle().Foreground(m.pal.warn).Render(c.Short)+" "+termsafe.Line(c.Subject))
	}
	height := r.h - 2
	offset := listWindow(m.commit+1, m.commitOffset, len(items), height)
	lines := renderList(items, m.commit+1, offset, height, r.w-2, m.focus == paneCommits, m.pal)
	return drawBox("[1] Commits", m.focus == paneCommits, r.w, r.h, lines, m.pal)
}

// viewFiles renders panel [2].
func (m *MergeReview) viewFiles(r rect) string {
	seen := 0
	for _, f := range m.files {
		if m.isSeen(f.Path) {
			seen++
		}
	}
	// Only the visible rows are rendered: a VM commit may touch many thousands of files.
	height := r.h - 2
	offset := listWindow(m.row, m.fileOffset, len(m.rows), height)
	visible := m.rows[offset:min(offset+max(height, 0), len(m.rows))]
	stats := m.dirStats()
	items := make([]string, 0, len(visible))
	for _, row := range visible {
		items = append(items, m.treeItem(row, stats, r.w-2))
	}
	lines := renderList(items, m.row-offset, 0, height, r.w-2, m.focus == paneFiles, m.pal)
	switch {
	case m.loadingFiles:
		lines = []string{lipgloss.NewStyle().Foreground(m.pal.dim).Render(" loading…")}
	case m.filesErr != nil:
		lines = []string{lipgloss.NewStyle().Foreground(m.pal.warn).Render(" " + termsafe.Line(m.filesErr.Error()))}
	case len(m.rows) == 0:
		lines = []string{lipgloss.NewStyle().Foreground(m.pal.dim).Render(" no changes")}
	}
	return drawBox(fmt.Sprintf("[2] Files %d/%d seen", seen, len(m.files)), m.focus == paneFiles, r.w, r.h, lines, m.pal)
}

// treeItem renders a tree row: review state, indentation, name and, for files, status
// and line counts. A directory shows ⚠ while it contains an unseen sensitive file
// (also when collapsed), ✓ when all its files are seen, and its seen/total count.
func (m *MergeReview) treeItem(r treeRow, dirs map[*treeNode]dirStat, w int) string {
	n := r.node
	indent := strings.Repeat("  ", r.depth)
	dim := lipgloss.NewStyle().Foreground(m.pal.dim)

	var mark, label, stats string
	if n.isDir() {
		s := dirs[n]
		mark = m.reviewMark(s.seen == s.total, s.unseenSensitive)
		arrow := "▾ "
		if m.collapsed[n.dir] {
			arrow = "▸ "
		}
		label = indent + dim.Render(arrow) + lipgloss.NewStyle().Foreground(m.pal.hunk).Render(termsafe.Line(n.name)+"/")
		stats = dim.Render(fmt.Sprintf("%d/%d", s.seen, s.total))
	} else {
		f := m.files[n.file]
		mark = m.reviewMark(m.isSeen(f.Path), f.IsSensitive())
		status := m.fileStatus(f.Status)
		name := termsafe.Line(n.name)
		if f.Status == "D" {
			// Struck through so a deleted file stands out even without colors.
			name = lipgloss.NewStyle().Foreground(status.color).Strikethrough(true).Render(name)
		}
		label = indent + lipgloss.NewStyle().Foreground(status.color).Bold(true).Render(status.letter) + " " + name
		stats = dim.Render(lineStats(f))
	}
	labelWidth := max(w-3-lipgloss.Width(stats)-1, 4)
	label = ansi.Truncate(label, labelWidth, "…")
	return " " + mark + padRight(label, labelWidth) + " " + stats
}

// dirStat is the review state of the files below a directory.
type dirStat struct {
	seen, total     int
	unseenSensitive bool
}

// dirStats computes the review state of every directory in one pass over the tree.
func (m *MergeReview) dirStats() map[*treeNode]dirStat {
	stats := make(map[*treeNode]dirStat)
	var walk func(n *treeNode) dirStat
	walk = func(n *treeNode) dirStat {
		if !n.isDir() {
			f := m.files[n.file]
			if m.isSeen(f.Path) {
				return dirStat{seen: 1, total: 1}
			}
			return dirStat{total: 1, unseenSensitive: f.IsSensitive()}
		}
		var s dirStat
		for _, child := range n.children {
			c := walk(child)
			s.seen += c.seen
			s.total += c.total
			s.unseenSensitive = s.unseenSensitive || c.unseenSensitive
		}
		stats[n] = s
		return s
	}
	walk(m.tree)
	return stats
}

// reviewMark renders the review state column: ✓ seen, ⚠ unseen sensitive.
func (m *MergeReview) reviewMark(seen, sensitive bool) string {
	switch {
	case seen:
		return lipgloss.NewStyle().Foreground(m.pal.ok).Render("✓ ")
	case sensitive:
		return lipgloss.NewStyle().Foreground(m.pal.warn).Render("⚠ ")
	}
	return "  "
}

// lineStats formats "+a −d" or "bin".
func lineStats(f review.File) string {
	if f.Binary {
		return "bin"
	}
	return fmt.Sprintf("+%d −%d", f.Added, f.Deleted)
}

// padRight pads s with spaces to width cells.
func padRight(s string, width int) string {
	if pad := width - lipgloss.Width(s); pad > 0 {
		return s + strings.Repeat(" ", pad)
	}
	return s
}

// viewDiff renders panel [3] with a file header.
func (m *MergeReview) viewDiff(r rect) string {
	var lines []string
	title := "[3] Diff"
	if len(m.files) > 0 {
		f := m.files[m.file]
		title = "[3] " + termsafe.Line(f.Path)
		lines = append(lines, m.fileInfo(f), m.fileReasons(f))
		switch {
		case m.err != nil:
			lines = append(lines, lipgloss.NewStyle().Foreground(m.pal.warn).Render(" "+termsafe.Line(m.err.Error())))
		case m.loading:
			lines = append(lines, lipgloss.NewStyle().Foreground(m.pal.dim).Render(" loading…"))
		default:
			end := min(m.scroll+m.diffHeight(), len(m.diff.lines))
			lines = append(lines, m.diff.lines[m.scroll:end]...)
		}
	}
	return drawBox(title, m.focus == paneDiff, r.w, r.h, lines, m.pal)
}

// fileInfo renders status (spelled out, colored), rename source, modes and scroll position.
func (m *MergeReview) fileInfo(f review.File) string {
	status := m.fileStatus(f.Status)
	head := status.word
	if f.OldPath != "" && f.OldPath != f.Path {
		head += " from " + termsafe.Line(f.OldPath)
	}
	parts := []string{lineStats(f)}
	if f.OldMode != f.NewMode && f.OldMode != "000000" && f.NewMode != "000000" {
		parts = append(parts, fmt.Sprintf("mode %s → %s", f.OldMode, f.NewMode))
	}
	if total := len(m.diff.lines); total > m.diffHeight() {
		parts = append(parts, fmt.Sprintf("%d%%", min((m.scroll+m.diffHeight())*100/total, 100)))
	}
	return " " + lipgloss.NewStyle().Foreground(status.color).Bold(true).Render(head) +
		lipgloss.NewStyle().Foreground(m.pal.dim).Render(" · "+strings.Join(parts, " · "))
}

// statusLook is how a git status letter is shown.
type statusLook struct {
	letter, word string
	color        color.Color
}

// fileStatus returns letter, word and color of a git status letter (A, M, D, R, C, T).
// Yellow stays reserved for ⚠ (sensitive), so no status looks like a warning.
func (m *MergeReview) fileStatus(status string) statusLook {
	switch status {
	case "A":
		return statusLook{letter: "A", word: "new file", color: m.pal.ok}
	case "D":
		return statusLook{letter: "D", word: "deleted", color: m.pal.alert}
	case "M":
		return statusLook{letter: "M", word: "modified", color: m.pal.accent}
	case "R":
		return statusLook{letter: "R", word: "renamed", color: m.pal.meta}
	case "C":
		return statusLook{letter: "C", word: "copied", color: m.pal.meta}
	case "T":
		return statusLook{letter: "T", word: "type changed", color: m.pal.meta}
	}
	return statusLook{letter: termsafe.Line(status), word: termsafe.Line(status), color: m.pal.dim}
}

// fileReasons renders the sensitivity, review state and view options of a file.
func (m *MergeReview) fileReasons(f review.File) string {
	var parts []string
	if f.IsSensitive() {
		parts = append(parts, lipgloss.NewStyle().Foreground(m.pal.warn).Render(" ⚠ "+strings.Join(f.Sensitive, ", ")))
	}
	if m.isSeen(f.Path) {
		parts = append(parts, lipgloss.NewStyle().Foreground(m.pal.ok).Render(" ✓ seen"))
	}
	if m.diff.truncated {
		parts = append(parts, lipgloss.NewStyle().Foreground(m.pal.warn).Bold(true).Render(" ⚠ diff cut – use 'kastl diff'"))
	}
	modes := []string{"unified"}
	if m.split {
		modes[0] = "split"
	}
	if m.opts.IgnoreWhitespace {
		modes = append(modes, "ignore whitespace")
	}
	modes = append(modes, fmt.Sprintf("context %d", m.opts.Context))
	parts = append(parts, lipgloss.NewStyle().Foreground(m.pal.dim).Render(" ["+strings.Join(modes, ", ")+"]"))
	return strings.Join(parts, " ")
}

// viewFooter renders the context-dependent, clickable key bar.
func (m *MergeReview) viewFooter() string {
	line, _ := renderButtons(m.footerKeys(), 1, m.pal)
	return ansi.Truncate(" "+line, m.width, "…")
}

// footerButtons returns the footer buttons with their screen positions (for clicks).
func (m *MergeReview) footerButtons() []button {
	_, buttons := renderButtons(m.footerKeys(), 1, m.pal)
	return buttons
}

// footerKeys returns the context-dependent key hints of the footer.
func (m *MergeReview) footerKeys() []button {
	var buttons []button
	switch m.focus {
	case paneCommits:
		buttons = []button{
			{key: "↑↓", label: "commit"}, {key: "enter", label: "files", action: actOpenDiff},
		}
	case paneFiles:
		buttons = []button{{key: "↑↓", label: "file"}}
		if m.onDir() {
			label := "collapse"
			if m.collapsed[m.rows[m.row].node.dir] {
				label = "expand"
			}
			buttons = append(buttons, button{key: "enter", label: label, action: actFold})
		} else {
			buttons = append(buttons,
				button{key: "enter", label: "diff", action: actOpenDiff},
				button{key: "space", label: "seen", action: actSeen})
		}
	case paneDiff:
		buttons = []button{
			{key: "↑↓", label: "scroll"}, {key: "n/N", label: "hunk", action: actNextHunk},
			{key: "space", label: "seen", action: actSeen}, {key: "esc", label: "files", action: actBack},
		}
	}
	// The actions come before the view options: the bar is cut at the right edge, and
	// v/w/+- are also in the help.
	if len(m.unseenSensitive()) > 0 {
		buttons = append(buttons, button{key: "A", label: "all seen", action: actSeenAll})
	}
	buttons = append(buttons,
		button{key: "m", label: "merge", action: actMerge},
		button{key: "v", label: "split", action: actSplit},
		button{key: "w", label: "whitespace", action: actWS},
		button{key: "+/-", label: "context", action: actMore},
		button{key: "?", label: "help", action: actHelp},
		button{key: "q", label: "quit", action: actQuit},
	)
	return buttons
}

// helpLines returns the help content.
func helpLines() []string {
	return []string{
		"",
		" Panels   1 commits · 2 files · 3 diff · tab / ←→ switch · mouse click",
		" Move     ↑↓ (j/k) · pgup/pgdn · home/end · mouse wheel",
		" Open     enter: commit → files → diff · esc: back",
		" Folders  enter / space / click: collapse, expand · ← collapse, parent · → expand",
		"",
		" Review   space  mark file as seen once its diff is shown (goes to the next one)",
		"          A      mark all files as seen without viewing them (asks first)",
		"          n / N  next / previous hunk (n at the end opens the next file)",
		"          v      unified / side-by-side",
		"          w      ignore whitespace (⚠ files cannot be marked as seen then)",
		"          + / -  more / less context",
		"",
		" Merge    m      fast-forward (locked until every ⚠ file is seen in",
		"                 'all changes'; marks in a single commit do not count)",
		" Quit     q",
		"",
		" ⚠ marks files executed or evaluated on the host (build files, scripts,",
		"   CI, editor settings, .kastl/), symlinks, files becoming executable,",
		"   submodules and binary files.",
		"",
		" Press any key or click to close.",
	}
}

// Run shows the review and reports whether the user confirmed the merge.
func Run(model *MergeReview) (bool, error) {
	final, err := tea.NewProgram(model).Run()
	if err != nil {
		return false, fmt.Errorf("run review ui: %w", err)
	}
	result, ok := final.(*MergeReview)
	return ok && result.Merge, nil
}
