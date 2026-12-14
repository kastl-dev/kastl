// Package tui implements the interactive terminal user interfaces of kastl.
package tui

import (
	"fmt"
	"image/color"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/charmbracelet/x/ansi"

	"github.com/kastl-dev/kastl/internal/review"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

const (
	// tabWidth is the number of spaces a tab is expanded to.
	tabWidth = 4
	// gutterWidth is the width of a line number column.
	gutterWidth = 5
	// continuationMark marks the continuation rows of a soft-wrapped line in the gutter.
	continuationMark = "↪"

	// maxDiffLines, maxDiffBytes and maxDiffRows bound the rendering of one file diff:
	// lines of the diff, bytes of their text and rendered (soft-wrapped) rows. Beyond them
	// the rest is replaced by a note, so a huge diff never blocks the UI.
	maxDiffLines = 5000
	maxDiffBytes = 2 << 20
	maxDiffRows  = 20000
	// maxHighlightBytes is the longest line that is syntax highlighted; longer lines
	// (minified code, data) are shown without colors.
	maxHighlightBytes = 4096
)

// palette holds the colors of the user interfaces.
type palette struct {
	addBg, addEmph, delBg, delEmph color.Color
	gutter, hunk, meta, warn, ok   color.Color
	dim, accent, selBg, text       color.Color
	// alert marks git work left to sync: uncommitted, unfetched, unmerged or unpushed.
	alert color.Color
	// border frames unfocused panels; focused ones use accent.
	border color.Color
	// selFocusBg is the background of the selected row in the focused panel.
	selFocusBg color.Color
	// key colors key hints in the footer and dialogs.
	key color.Color
	// busy marks running jobs and progress.
	busy color.Color
}

// defaultPalette returns colors for dark terminals in the kastl brand colors (brand.go):
// ember accents, Snow text, warm grays. State colors (ok, warn, alert, busy) and the diff
// colors keep their usual meaning (Catppuccin Mocha, like the syntax highlighting).
func defaultPalette() palette {
	return palette{
		addBg:      lipgloss.Color("#1e3a2c"),
		addEmph:    lipgloss.Color("#2d5a3d"),
		delBg:      lipgloss.Color("#3d2030"),
		delEmph:    lipgloss.Color("#6e2f45"),
		gutter:     lipgloss.Color("#6e6e69"),
		hunk:       lipgloss.Color("#94e2d5"),
		meta:       lipgloss.Color("#cba6f7"),
		warn:       lipgloss.Color("#f9e2af"),
		ok:         lipgloss.Color("#a6e3a1"),
		dim:        lipgloss.Color(brandGray),
		accent:     lipgloss.Color(brandGlut),
		selBg:      lipgloss.Color("#262523"),
		text:       lipgloss.Color(brandSnow),
		alert:      lipgloss.Color("#f38ba8"),
		border:     lipgloss.Color("#3a3a37"),
		selFocusBg: lipgloss.Color("#3d2a20"),
		key:        lipgloss.Color(brandGlutLight),
		busy:       lipgloss.Color("#74c7ec"),
	}
}

// highlighter colors source code with chroma.
type highlighter struct {
	lexer chroma.Lexer
	style *chroma.Style
}

// newHighlighter returns a highlighter for the file name (plain text if unknown).
func newHighlighter(path string) highlighter {
	lexer := lexers.Match(path)
	if lexer == nil {
		lexer = lexers.Fallback
	}
	return highlighter{lexer: chroma.Coalesce(lexer), style: styles.Get("catppuccin-mocha")}
}

// segment is a piece of a line with a foreground color.
type segment struct {
	text  string
	start int
	fg    color.Color
}

// segments tokenizes a single line. Highlighting is per line, so multi-line
// constructs (block comments, raw strings) may be colored approximately.
// The segments always add up to exactly line: termsafe must see the original bytes
// (e.g. a lone CR, which chroma's default EnsureLF would turn into a newline), and
// the changed spans are byte offsets into line. If chroma changed the text anyway
// (invalid UTF-8 becomes U+FFFD), the line is not highlighted.
func (h highlighter) segments(line string) []segment {
	plain := []segment{{text: line}}
	it, err := h.lexer.Tokenise(&chroma.TokeniseOptions{State: "root", EnsureLF: false}, line)
	if err != nil {
		return plain
	}

	var (
		out []segment
		pos int
	)
	for tok := it(); tok != chroma.EOF; tok = it() {
		if tok.Value == "" {
			continue
		}
		if !strings.HasPrefix(line[pos:], tok.Value) {
			return plain
		}
		var fg color.Color
		entry := h.style.Get(tok.Type)
		if entry.Colour.IsSet() {
			fg = lipgloss.Color(entry.Colour.String())
		}
		out = append(out, segment{text: tok.Value, start: pos, fg: fg})
		pos += len(tok.Value)
	}
	if pos != len(line) {
		return plain
	}
	return out
}

// renderCode renders a line of code with syntax colors on bg and emphasized
// spans on emph, soft-wrapped to rows of width cells (at least one, at most maxRows).
// Nothing is cut off silently: a long line continues on the next rows, so text far to
// the right (e.g. after many spaces) stays visible. cut reports that maxRows was reached
// before the end of the line.
func renderCode(h highlighter, line string, spans []review.Span, bg, emph color.Color, width, maxRows int) (rows []string, cut bool) {
	segs := []segment{{text: line}}
	if len(line) <= maxHighlightBytes {
		segs = h.segments(line)
	}
	var pieces []styledText
	for _, seg := range segs {
		// Split segments at span boundaries so emphasized parts get their own background.
		for _, part := range splitAtSpans(seg, spans) {
			style := lipgloss.NewStyle()
			if part.fg != nil {
				style = style.Foreground(part.fg)
			}
			switch {
			case part.emph && emph != nil:
				style = style.Background(emph)
			case bg != nil:
				style = style.Background(bg)
			}
			// Untrusted file content: neutralize terminal control sequences.
			pieces = append(pieces, styledText{text: expandTabs(termsafe.String(part.text)), style: style})
		}
	}
	return wrapStyled(pieces, width, maxRows, styleBg(bg))
}

// styledText is a piece of text rendered with one style.
type styledText struct {
	text  string
	style lipgloss.Style
}

// wrapStyled breaks the pieces into rows of exactly width cells (padded with pad) at
// grapheme boundaries. It returns at least one and at most maxRows rows; cut reports
// that text was left over. The text must not contain control characters (termsafe).
func wrapStyled(pieces []styledText, width, maxRows int, pad lipgloss.Style) (rows []string, cut bool) {
	width, maxRows = max(width, 1), max(maxRows, 1)
	var (
		row strings.Builder
		col int
		// pending is the text of the current piece on the current row.
		pending strings.Builder
	)
	flush := func(style lipgloss.Style) {
		if pending.Len() > 0 {
			row.WriteString(style.Render(pending.String()))
			pending.Reset()
		}
	}
	endRow := func() {
		if fill := width - col; fill > 0 {
			row.WriteString(pad.Render(strings.Repeat(" ", fill)))
		}
		rows = append(rows, row.String())
		row.Reset()
		col = 0
	}
	for _, p := range pieces {
		for rest := p.text; rest != ""; {
			cluster, w := ansi.FirstGraphemeCluster(rest, ansi.GraphemeWidth)
			if cluster == "" {
				cluster, w = rest[:1], 1 // Never loop forever, whatever the segmentation does.
			}
			if col > 0 && col+w > width {
				flush(p.style)
				endRow()
				if len(rows) >= maxRows {
					return rows, true
				}
			}
			pending.WriteString(cluster)
			col += w
			rest = rest[len(cluster):]
		}
		flush(p.style)
	}
	endRow()
	return rows, false
}

// part is a segment piece that is either inside or outside a changed span.
type part struct {
	text string
	fg   color.Color
	emph bool
}

// splitAtSpans splits a segment at the boundaries of the changed spans.
func splitAtSpans(seg segment, spans []review.Span) []part {
	if len(spans) == 0 {
		return []part{{text: seg.text, fg: seg.fg}}
	}

	var parts []part
	end := seg.start + len(seg.text)
	for pos := seg.start; pos < end; {
		inside, next := spanState(spans, pos, end)
		parts = append(parts, part{text: seg.text[pos-seg.start : next-seg.start], fg: seg.fg, emph: inside})
		pos = next
	}
	return parts
}

// spanState reports whether pos is inside a span and where that state changes (bounded by end).
func spanState(spans []review.Span, pos, end int) (bool, int) {
	next := end
	for _, sp := range spans {
		if pos >= sp.Start && pos < sp.End {
			return true, min(sp.End, end)
		}
		if sp.Start > pos && sp.Start < next {
			next = sp.Start
		}
	}
	return false, next
}

// expandTabs replaces tabs with spaces.
func expandTabs(s string) string {
	return strings.ReplaceAll(s, "\t", strings.Repeat(" ", tabWidth))
}

// lineNo formats a line number for the gutter (empty for 0).
func lineNo(n int) string {
	if n == 0 {
		return strings.Repeat(" ", gutterWidth)
	}
	return fmt.Sprintf("%*s", gutterWidth, strconv.Itoa(n))
}

// renderedDiff is a diff rendered to terminal rows: long lines are soft-wrapped, so one
// diff line may take several rows.
type renderedDiff struct {
	lines []string
	// hunks are the row indexes of hunk headers (for n/N navigation).
	hunks []int
	// truncated is set if the diff exceeded the rendering limits: only its beginning is
	// shown, followed by a note.
	truncated bool
	// total is the number of lines of the diff (meta lines, hunk headers and code).
	total int
}

// diffLines returns the number of lines of a diff: meta lines, hunk headers and code lines.
func diffLines(d *review.FileDiff) int {
	n := len(d.Meta)
	for _, hunk := range d.Hunks {
		n += 1 + len(hunk.Lines)
	}
	return n
}

// diffBudget tracks how much of a diff was rendered against the limits.
type diffBudget struct {
	lines, bytes, rows int
}

// exhausted reports whether nothing more may be rendered.
func (b diffBudget) exhausted() bool {
	return b.lines >= maxDiffLines || b.bytes >= maxDiffBytes || b.rows >= maxDiffRows
}

// renderDiff renders a file diff in unified or side-by-side layout for the given width.
// Rendering is bounded (maxDiffLines, maxDiffBytes, maxDiffRows): beyond the limits the
// rest is replaced by a note and the result is marked truncated.
func renderDiff(f review.File, d *review.FileDiff, split bool, width int, pal palette) renderedDiff {
	out := renderedDiff{total: diffLines(d)}
	var budget diffBudget
	add := func(rows []string, cut bool, lines, bytes int) {
		out.lines = append(out.lines, rows...)
		out.truncated = out.truncated || cut
		budget.lines += lines
		budget.bytes += bytes
		budget.rows = len(out.lines)
	}
	text := func(s string, style lipgloss.Style) {
		rows, cut := wrapStyled([]styledText{{text: s, style: style}}, width, maxDiffRows-len(out.lines), lipgloss.NewStyle())
		add(rows, cut, 1, len(s))
	}

	metaStyle := lipgloss.NewStyle().Foreground(pal.meta)
	for _, m := range d.Meta {
		if budget.exhausted() || out.truncated {
			out.truncated = true
			break
		}
		text(termsafe.Line(m), metaStyle)
	}
	switch {
	case f.Binary && len(d.Hunks) > 0:
		text("binary file – shown as text", metaStyle)
	case f.Binary:
		text("binary file – content not shown", metaStyle)
	}
	if len(d.Hunks) == 0 && !f.Binary {
		text("no content changes", lipgloss.NewStyle().Foreground(pal.dim))
	}

	h := newHighlighter(f.Path)
	hunkStyle := lipgloss.NewStyle().Foreground(pal.hunk)
hunks:
	for _, hunk := range d.Hunks {
		if budget.exhausted() || out.truncated {
			out.truncated = true
			break
		}
		out.hunks = append(out.hunks, len(out.lines))
		text(termsafe.Line(hunk.Header), hunkStyle)
		if split {
			for _, row := range hunk.Rows() {
				if budget.exhausted() || out.truncated {
					out.truncated = true
					break hunks
				}
				// Count each diff line once, like the unified view: a context line is on
				// both sides, and the limits must not depend on the layout.
				lines, bytes := 0, 0
				sides := []*review.Line{row.Left, row.Right}
				if row.Left == row.Right {
					sides = sides[:1]
				}
				for _, l := range sides {
					if l != nil {
						lines, bytes = lines+1, bytes+len(l.Text)
					}
				}
				rows, cut := renderSplitRow(h, row, width, maxDiffRows-len(out.lines), pal)
				add(rows, cut, lines, bytes)
			}
			continue
		}
		for _, line := range hunk.Lines {
			if budget.exhausted() || out.truncated {
				out.truncated = true
				break hunks
			}
			rows, cut := renderUnifiedLine(h, line, width, maxDiffRows-len(out.lines), pal)
			add(rows, cut, 1, len(line.Text))
		}
	}
	if out.truncated {
		note := fmt.Sprintf("⚠ diff too large (%d lines) – the rest is not shown; view it with 'kastl diff'", out.total)
		rows, _ := wrapStyled([]styledText{{text: note, style: lipgloss.NewStyle().Foreground(pal.warn).Bold(true)}}, width, 3, lipgloss.NewStyle())
		out.lines = append(out.lines, rows...)
	}
	return out
}

// continuationGutter returns the gutter of a continuation row of a soft-wrapped line:
// blank line numbers ending in a continuation marker, as wide as numbers cells.
func continuationGutter(numbers int) string {
	return strings.Repeat(" ", max(numbers-1, 0)) + continuationMark
}

// renderUnifiedLine renders one line with both line numbers and a +/- marker, soft-wrapped
// to at most maxRows rows. Only the first row has line numbers; the others are marked as
// continuation rows in the gutter.
func renderUnifiedLine(h highlighter, l review.Line, width, maxRows int, pal palette) ([]string, bool) {
	gutter := lipgloss.NewStyle().Foreground(pal.gutter)
	marker, bg, emph := " ", color.Color(nil), color.Color(nil)
	switch l.Kind {
	case review.Added:
		marker, bg, emph = "+", pal.addBg, pal.addEmph
	case review.Deleted:
		marker, bg, emph = "-", pal.delBg, pal.delEmph
	}

	first := gutter.Render(lineNo(l.Old)+" "+lineNo(l.New)+" ") + styleBg(bg).Render(marker+" ")
	next := gutter.Render(continuationGutter(2*gutterWidth+1)+" ") + styleBg(bg).Render(marker+" ")
	codeWidth := max(width-lipgloss.Width(first), 1)
	rows, cut := renderCode(h, l.Text, l.Changed, bg, emph, codeWidth, maxRows)
	for i := range rows {
		if i == 0 {
			rows[i] = first + rows[i]
		} else {
			rows[i] = next + rows[i]
		}
	}
	return rows, cut
}

// renderSplitRow renders a side-by-side row: old version left, new version right. Long
// lines wrap on both sides independently; the shorter side is padded with blank rows.
func renderSplitRow(h highlighter, row review.Row, width, maxRows int, pal palette) ([]string, bool) {
	half := max((width-1)/2, 1)
	sep := lipgloss.NewStyle().Foreground(pal.gutter).Render("│")
	left, leftCut := renderSide(h, row.Left, true, half, maxRows, pal)
	right, rightCut := renderSide(h, row.Right, false, width-half-1, maxRows, pal)
	n := max(len(left), len(right))
	left = padSide(left, row.Left, n, half, pal)
	right = padSide(right, row.Right, n, width-half-1, pal)
	rows := make([]string, n)
	for i := range rows {
		rows[i] = left[i] + sep + right[i]
	}
	return rows, leftCut || rightCut
}

// renderSide renders one side of a split row, soft-wrapped like renderUnifiedLine.
func renderSide(h highlighter, l *review.Line, left bool, width, maxRows int, pal palette) ([]string, bool) {
	if l == nil {
		return nil, false
	}
	gutter := lipgloss.NewStyle().Foreground(pal.gutter)
	bg, emph := sideColors(l, pal)
	num := l.New
	if left {
		num = l.Old
	}

	first := gutter.Render(lineNo(num) + " ")
	next := gutter.Render(continuationGutter(gutterWidth) + " ")
	codeWidth := max(width-lipgloss.Width(first), 1)
	rows, cut := renderCode(h, l.Text, l.Changed, bg, emph, codeWidth, maxRows)
	for i := range rows {
		if i == 0 {
			rows[i] = first + rows[i]
		} else {
			rows[i] = next + rows[i]
		}
	}
	return rows, cut
}

// sideColors returns the background and emphasis colors of a line in the split view.
func sideColors(l *review.Line, pal palette) (color.Color, color.Color) {
	switch l.Kind {
	case review.Added:
		return pal.addBg, pal.addEmph
	case review.Deleted:
		return pal.delBg, pal.delEmph
	}
	return nil, nil
}

// padSide pads the rows of one split side to n rows of width cells: blank rows on the
// line's background below a shorter line, or the empty-side background without a line.
func padSide(rows []string, l *review.Line, n, width int, pal palette) []string {
	if len(rows) >= n {
		return rows
	}
	blank := lipgloss.NewStyle().Background(pal.selBg).Render(strings.Repeat(" ", width))
	if l != nil {
		bg, _ := sideColors(l, pal)
		blank = strings.Repeat(" ", min(gutterWidth+1, width)) + styleBg(bg).Render(strings.Repeat(" ", max(width-gutterWidth-1, 0)))
	}
	for len(rows) < n {
		rows = append(rows, blank)
	}
	return rows
}

// styleBg returns a style with an optional background.
func styleBg(bg color.Color) lipgloss.Style {
	if bg == nil {
		return lipgloss.NewStyle()
	}
	return lipgloss.NewStyle().Background(bg)
}
