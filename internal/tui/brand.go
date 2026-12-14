package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
)

// Brand colors of the kastl logo (bin/logo/README.md, "color-on-dark"). The UI uses
// them for everything that is not a state color (ok, warn, alert, busy) or part of a diff.
const (
	// brandGlut is the ember of the symbol: graphics and accents (5.5:1 on #111).
	brandGlut = "#EB5E28"
	// brandGlutLight is the ember for text on dark backgrounds (8.7:1 on #111).
	brandGlutLight = "#FF9466"
	// brandInk is the darkest tone, text on ember.
	brandInk = "#111111"
	// brandSnow is the wordmark color on dark backgrounds.
	brandSnow = "#F4F4F1"
	// brandGray is the slogan color on dark backgrounds.
	brandGray = "#A3A39E"
)

// slogan is the kastl slogan (Austrian dialect: "box closed – peace and quiet").
const slogan = "Kastl zua – Ruah is"

// logoSymbol returns the symbol drawn with box characters: the rounded frame with the gap
// at the bottom right, the k inside, its leg leaving through the gap. All rows have the
// same width.
func logoSymbol() []string {
	return []string{
		"╭──────╮",
		"│ │ ╱  │",
		"│ │╱╲  │",
		"│ │  ╲ ╵",
		"│ │   ╲ ",
		"╰────╴ ╲",
	}
}

// brandMark renders the one-line mark for headers: the k on an ember badge and the wordmark.
func brandMark(pal palette) string {
	badge := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(brandInk)).Background(pal.accent).Render(" k ")
	return badge + lipgloss.NewStyle().Bold(true).Foreground(pal.text).Render(" kastl")
}

// brandLogo renders the symbol with wordmark and slogan next to it, or only the symbol
// if width is too small for the text. Each line is padded to the same width.
func brandLogo(pal palette, width int) []string {
	symbol := lipgloss.NewStyle().Foreground(pal.accent)
	text := map[int]string{
		2: lipgloss.NewStyle().Bold(true).Foreground(pal.text).Render("kastl"),
		3: lipgloss.NewStyle().Foreground(pal.dim).Render(slogan),
	}
	rows := logoSymbol()
	withText := width >= lipgloss.Width(rows[0])+3+lipgloss.Width(slogan)

	lines := make([]string, 0, len(rows))
	for i, row := range rows {
		line := symbol.Render(row)
		if withText && text[i] != "" {
			line += "   " + text[i]
		}
		lines = append(lines, line)
	}
	return padBlock(lines)
}

// padBlock pads all lines to the width of the widest one, so the block can be centered.
func padBlock(lines []string) []string {
	widest := 0
	for _, line := range lines {
		widest = max(widest, lipgloss.Width(line))
	}
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = line + strings.Repeat(" ", widest-lipgloss.Width(line))
	}
	return out
}
