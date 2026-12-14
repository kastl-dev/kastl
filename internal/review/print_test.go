package review

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// osc52 is a terminal sequence that writes "evil" to the clipboard.
const osc52 = "\x1b]52;c;ZXZpbA==\x07"

// hostileRepo creates a repository whose "vm" branch has a commit message, branch name and
// file content with terminal control sequences.
func hostileRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	write(t, dir, "a.txt", "one\ntwo\n", 0o644)
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "base")

	gitIn(t, dir, "checkout", "-q", "-b", "vm\u202e")
	// "++ b/x" and "-- a/x" lines inside a hunk look like file headers to a naive parser.
	write(t, dir, "a.txt", "one\n+ b/x\n"+osc52+"\x1b[2J\n\u202eevil\n", 0o644)
	gitIn(t, dir, "commit", "-q", "-am", "subject "+osc52+"\x1b[1A\x9b31m")
	gitIn(t, dir, "checkout", "-q", "main")
	return dir
}

// assertNeutralized checks that no control character other than newline, tab and the
// SGR sequences added by the renderer remains.
func assertNeutralized(t *testing.T, out string) {
	t.Helper()
	assert.NotContains(t, out, "\x07")
	assert.NotContains(t, out, "\x1b]")
	assert.NotContains(t, out, "\x1b[2J")
	assert.NotContains(t, out, "\x1b[1A")
	assert.NotContains(t, out, "\u009b")
	assert.NotContains(t, out, "\u202e")
}

func TestRenderLog(t *testing.T) {
	dir := hostileRepo(t)
	src := Source{Dir: dir, Base: "HEAD", Head: "vm\u202e"}
	raw, err := src.LogGraph(context.Background())
	require.NoError(t, err)

	for _, color := range []bool{false, true} {
		out := RenderLog(raw, color)
		assertNeutralized(t, out)
		assert.Contains(t, out, "subject ␛]52;c;ZXZpbA==␇␛[1A⟨U+009B⟩31m")
		assert.Contains(t, out, "vm⟨U+202E⟩")
		if !color {
			assert.NotContains(t, out, "\x1b")
			assert.True(t, strings.HasPrefix(out, "* "), out)
		}
	}
}

func TestRenderLogEmpty(t *testing.T) {
	src := Source{Dir: hostileRepo(t), Base: "vm\u202e", Head: "vm\u202e"}
	raw, err := src.LogGraph(context.Background())
	require.NoError(t, err)
	assert.Empty(t, RenderLog(raw, true))
}

func TestRenderLogGraphLines(t *testing.T) {
	raw := "*   \x00abc\x00\x00Merge\n|\\  \n| * \x00def\x00HEAD -> main\x00side\n"
	assert.Equal(t, "*   abc Merge\n|\\  \n| * def (HEAD -> main) side\n", RenderLog(raw, false))
}

func TestRenderDiff(t *testing.T) {
	src := Source{Dir: hostileRepo(t), Base: "HEAD", Head: "vm\u202e"}
	raw, err := src.UnifiedDiff(context.Background(), false)
	require.NoError(t, err)

	plain := RenderDiff(raw, false)
	assertNeutralized(t, plain)
	assert.NotContains(t, plain, "\x1b")
	assert.Contains(t, plain, "+␛]52;c;ZXZpbA==␇␛[2J\n")
	assert.Contains(t, plain, "+⟨U+202E⟩evil\n")

	colored := RenderDiff(raw, true)
	assertNeutralized(t, colored)
	// The hunk line "++ b/x" is an added line, not a header (bold).
	assert.Contains(t, colored, styleGreen+"++ b/x"+styleReset)
	assert.Contains(t, colored, styleRed+"-two"+styleReset)
	assert.Contains(t, colored, styleBold+"diff --git a/a.txt b/a.txt"+styleReset)
}

func TestRenderDiffHunks(t *testing.T) {
	raw := strings.Join([]string{
		"diff --git a/x b/x",
		"--- a/x",
		"+++ b/x",
		"@@ -1,2 +1,2 @@ func \x1b[31mctx",
		"--- a/y",
		" keep",
		"\\ No newline at end of file",
		"+++ b/y",
		"diff --git a/y b/y",
		"@@ -0,0 +1 @@",
		"+new",
	}, "\n") + "\n"

	out := RenderDiff(raw, true)
	assert.Equal(t, strings.Join([]string{
		styleBold + "diff --git a/x b/x" + styleReset,
		styleBold + "--- a/x" + styleReset,
		styleBold + "+++ b/x" + styleReset,
		styleCyan + "@@ -1,2 +1,2 @@" + styleReset + " func ␛[31mctx",
		styleRed + "--- a/y" + styleReset,
		" keep",
		styleDim + "\\ No newline at end of file" + styleReset,
		styleGreen + "+++ b/y" + styleReset,
		styleBold + "diff --git a/y b/y" + styleReset,
		styleCyan + "@@ -0,0 +1 @@" + styleReset,
		styleGreen + "+new" + styleReset,
	}, "\n")+"\n", out)
}

func TestParseHunkLengths(t *testing.T) {
	tests := []struct {
		header         string
		oldLen, newLen int
	}{
		{"@@ -1,3 +1,4 @@", 3, 4},
		{"@@ -1 +1 @@ ctx", 1, 1},
		{"@@ -0,0 +1,2 @@", 0, 2},
		{"@@ -1,x +1,-2 @@", 0, 0},
		{"@@", 0, 0},
	}
	for _, tt := range tests {
		oldLen, newLen := parseHunkLengths(tt.header)
		assert.Equal(t, tt.oldLen, oldLen, tt.header)
		assert.Equal(t, tt.newLen, newLen, tt.header)
	}
}

func TestRenderStat(t *testing.T) {
	src := Source{Dir: hostileRepo(t), Base: "HEAD", Head: "vm\u202e"}
	raw, err := src.UnifiedDiff(context.Background(), true)
	require.NoError(t, err)
	assert.Contains(t, RenderStat(raw, false), "a.txt | 4 +++-")

	raw = " x\x1b[2J | 3 ++-\n y | Bin 0 -> 3 bytes\n 2 files changed, 2 insertions(+), 1 deletion(-)\n"
	assert.Equal(t,
		" x␛[2J | 3 "+styleGreen+"++"+styleReset+styleRed+"-"+styleReset+"\n"+
			" y | Bin 0 -> 3 bytes\n"+
			" 2 files changed, 2 insertions(+), 1 deletion(-)\n",
		RenderStat(raw, true))
}
