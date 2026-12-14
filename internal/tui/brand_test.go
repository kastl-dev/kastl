package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/inventory"
)

func TestLogoSymbolRowsHaveEqualWidth(t *testing.T) {
	rows := logoSymbol()
	require.NotEmpty(t, rows)
	for i, row := range rows {
		assert.Equal(t, lipgloss.Width(rows[0]), lipgloss.Width(row), "row %d", i)
	}
}

func TestBrandLogo(t *testing.T) {
	pal := defaultPalette()

	wide := brandLogo(pal, 80)
	require.Len(t, wide, len(logoSymbol()))
	joined := ansi.Strip(wide[2] + "\n" + wide[3])
	assert.Contains(t, joined, "kastl")
	assert.Contains(t, joined, slogan)
	for _, line := range wide {
		assert.Equal(t, lipgloss.Width(wide[0]), lipgloss.Width(line), "lines are padded to one width")
	}

	narrow := brandLogo(pal, 12)
	for i, line := range narrow {
		assert.Equal(t, logoSymbol()[i], ansi.Strip(line), "only the symbol when the text does not fit")
	}
}

func TestBrandMark(t *testing.T) {
	assert.Equal(t, " k  kastl", ansi.Strip(brandMark(defaultPalette())))
}

func TestOverviewEmptyShowsLogo(t *testing.T) {
	o := newOverview(t, &fakeBackend{inv: &inventory.Inventory{}})
	frame := ansi.Strip(o.View().Content)
	assert.Contains(t, frame, logoSymbol()[0])
	assert.Contains(t, frame, slogan)
	assert.Contains(t, frame, "run 'kastl start' in a project")

	// Too low for the logo: only the hint.
	o.Update(tea.WindowSizeMsg{Width: 140, Height: 10})
	frame = ansi.Strip(o.View().Content)
	assert.NotContains(t, frame, logoSymbol()[0])
	assert.Contains(t, frame, "no VMs")
}

func TestHeadersShowBrandMark(t *testing.T) {
	o := newOverview(t, &fakeBackend{inv: newFakeInventory(t)})
	assert.Contains(t, ansi.Strip(o.View().Content), " k  kastl v1.2.3")

	m := newModel(t)
	assert.Contains(t, ansi.Strip(m.View().Content), " k  kastl · merge · main ← vm")
}
