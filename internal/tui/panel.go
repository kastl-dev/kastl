package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// rect is a screen area used for mouse hit testing.
type rect struct {
	x, y, w, h int
}

// contains reports whether the cell (x, y) lies inside the rect.
func (r rect) contains(x, y int) bool {
	return x >= r.x && x < r.x+r.w && y >= r.y && y < r.y+r.h
}

// innerRow returns the content row (0-based) of y inside a bordered box, or -1.
func (r rect) innerRow(y int) int {
	row := y - r.y - 1
	if row < 0 || row >= r.h-2 {
		return -1
	}
	return row
}

// drawBox renders a rounded box of w×h cells with a title in the top border, like lazygit.
// Content lines are truncated or padded to the inner width; missing lines are blank.
func drawBox(title string, focused bool, w, h int, content []string, pal palette) string {
	w, h = max(w, 4), max(h, 2)
	border := lipgloss.NewStyle().Foreground(pal.border)
	titleStyle := lipgloss.NewStyle().Foreground(pal.dim)
	if focused {
		border = border.Foreground(pal.accent)
		titleStyle = titleStyle.Foreground(pal.accent).Bold(true)
	}

	inner := w - 2
	label := ansi.Truncate(" "+title+" ", max(inner-1, 0), "…")
	top := border.Render("╭─") + titleStyle.Render(label) +
		border.Render(strings.Repeat("─", max(inner-1-lipgloss.Width(label), 0))+"╮")

	lines := make([]string, 0, h)
	lines = append(lines, top)
	for i := 0; i < h-2; i++ {
		line := ""
		if i < len(content) {
			line = ansi.Truncate(content[i], inner, "…")
		}
		lines = append(lines, border.Render("│")+padRight(line, inner)+border.Render("│"))
	}
	lines = append(lines, border.Render("╰"+strings.Repeat("─", inner)+"╯"))
	return strings.Join(lines, "\n")
}

// listWindow returns the first visible index so that sel stays visible in height rows.
func listWindow(sel, offset, n, height int) int {
	if height <= 0 || n <= height {
		return 0
	}
	if sel < offset {
		offset = sel
	}
	if sel >= offset+height {
		offset = sel - height + 1
	}
	return max(min(offset, n-height), 0)
}

// renderList renders the visible items with the selected one highlighted.
func renderList(items []string, sel, offset, height, width int, focused bool, pal palette) []string {
	var out []string
	for i := offset; i < len(items) && i < offset+height; i++ {
		line := padRight(ansi.Truncate(items[i], width, "…"), width)
		if i == sel {
			style := ansi.Style{}.BackgroundColor(pal.selBg)
			if focused {
				style = ansi.Style{}.Bold().BackgroundColor(pal.selFocusBg)
			}
			// Styled parts of the item end with a reset, which would also end the
			// highlight: apply it again after each one so it spans the whole row.
			highlight := style.String()
			line = highlight + strings.ReplaceAll(strings.ReplaceAll(line, "\x1b[0m", "\x1b[m"), "\x1b[m", "\x1b[m"+highlight) + "\x1b[m"
		}
		out = append(out, line)
	}
	return out
}

// button is a clickable key hint in the footer or a dialog.
type button struct {
	key    string
	label  string
	action string
	x0, x1 int
}

// renderButtons renders key hints and records their x ranges (starting at x) for clicks.
func renderButtons(buttons []button, x int, pal palette) (string, []button) {
	keyStyle := lipgloss.NewStyle().Foreground(pal.key).Bold(true)
	labelStyle := lipgloss.NewStyle().Foreground(pal.dim)

	var (
		sb  strings.Builder
		out = make([]button, 0, len(buttons))
	)
	for i, b := range buttons {
		if i > 0 {
			sb.WriteString(labelStyle.Render("  "))
			x += 2
		}
		text := keyStyle.Render(b.key) + labelStyle.Render(" "+b.label)
		w := lipgloss.Width(text)
		b.x0, b.x1 = x, x+w
		out = append(out, b)
		sb.WriteString(text)
		x += w
	}
	return sb.String(), out
}

// hitButton returns the action of the button at x, or "".
func hitButton(buttons []button, x int) string {
	for _, b := range buttons {
		if x >= b.x0 && x < b.x1 {
			return b.action
		}
	}
	return ""
}

// dialog renders a centered confirmation box with clickable buttons. It returns the
// rendered area (width×height), the absolute x ranges of the buttons and their row (y).
func dialog(title string, body []string, buttons []button, width, height, top int, pal palette) (string, []button, int) {
	inner := 0
	for _, l := range append([]string{title}, body...) {
		inner = max(inner, lipgloss.Width(l))
	}
	rendered, _ := renderButtons(buttons, 0, pal)
	inner = min(max(inner, lipgloss.Width(rendered))+4, max(width-4, 10))
	boxW, boxH := inner+2, len(body)+4

	left := max((width-boxW)/2, 0)
	rowY := top + max((height-boxH)/2, 0) + boxH - 2
	// Content starts after the border and a leading space.
	line, placed := renderButtons(buttons, left+2, pal)

	content := append([]string{}, body...)
	content = append(content, "", " "+line)
	for i := range content[:len(body)] {
		content[i] = " " + content[i]
	}
	box := drawBox(title, true, boxW, boxH, content, pal)
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, box), placed, rowY
}
