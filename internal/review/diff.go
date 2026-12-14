package review

import (
	"strconv"
	"strings"
)

// LineKind is the kind of a diff line.
type LineKind int

const (
	// Context is an unchanged line.
	Context LineKind = iota
	// Added is a line only in the new version.
	Added
	// Deleted is a line only in the old version.
	Deleted
)

// Line is a single line of a hunk.
type Line struct {
	Kind LineKind
	// Old and New are 1-based line numbers; 0 if the line does not exist on that side.
	Old  int
	New  int
	Text string
	// Changed marks byte ranges that differ from the paired line (intra-line highlight).
	Changed []Span
}

// Span is a half-open byte range [Start, End).
type Span struct {
	Start, End int
}

// Hunk is a block of changes.
type Hunk struct {
	Header string
	Lines  []Line
}

// FileDiff is the parsed diff of a single file.
type FileDiff struct {
	// Meta holds header lines such as mode changes or "Binary files differ".
	Meta  []string
	Hunks []Hunk
}

// Row is one row of a side-by-side view; Left or Right may be nil.
type Row struct {
	Left, Right *Line
}

// ParseDiff parses unified diff output of a single file and computes intra-line highlights.
//
// The line counts of the "@@" headers decide which lines belong to a hunk (like
// RenderDiff), so an empty line inside a hunk is an empty context line (git prints
// those without the leading space with diff.suppressBlankEmpty). Every "diff --git"
// line starts a new block: for a type change (e.g. file → symlink) git prints a
// deletion and an addition of the same path. Both blocks are merged into the result,
// their header lines into Meta and their hunks in order.
func ParseDiff(out string) *FileDiff {
	d := &FileDiff{}
	var (
		hunk             *Hunk
		oldLine, newLine int
		oldLeft, newLeft int
	)
	for _, text := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		inHunk := hunk != nil && (oldLeft > 0 || newLeft > 0)
		switch {
		case strings.HasPrefix(text, "diff --git "):
			// Never content: content lines start with " ", "+", "-" or are empty.
			hunk = nil
			oldLeft, newLeft = 0, 0
		case inHunk && strings.HasPrefix(text, "+"):
			hunk.Lines = append(hunk.Lines, Line{Kind: Added, New: newLine, Text: text[1:]})
			newLine++
			newLeft--
		case inHunk && strings.HasPrefix(text, "-"):
			hunk.Lines = append(hunk.Lines, Line{Kind: Deleted, Old: oldLine, Text: text[1:]})
			oldLine++
			oldLeft--
		case strings.HasPrefix(text, `\`):
			// Ignored: "\ No newline at end of file" is informational.
		case inHunk:
			// " text", or "" for a blank line with diff.suppressBlankEmpty.
			hunk.Lines = append(hunk.Lines, Line{Kind: Context, Old: oldLine, New: newLine, Text: strings.TrimPrefix(text, " ")})
			oldLine++
			newLine++
			oldLeft--
			newLeft--
		case strings.HasPrefix(text, "@@"):
			d.Hunks = append(d.Hunks, Hunk{Header: text})
			hunk = &d.Hunks[len(d.Hunks)-1]
			oldLine, newLine = parseHunkHeader(text)
			oldLeft, newLeft = parseHunkLengths(text)
		case hunk == nil:
			if isMeta(text) {
				d.Meta = append(d.Meta, text)
			}
		default:
			// Ignored: text after the counted lines of a hunk (malformed input).
		}
	}

	budget := maxDiffIntraLineCells
	for i := range d.Hunks {
		highlightChanges(&d.Hunks[i], &budget)
	}
	return d
}

// isMeta reports whether a header line is worth showing (not the ---/+++/diff/index lines).
func isMeta(text string) bool {
	for _, prefix := range []string{"diff --git", "index ", "--- ", "+++ "} {
		if strings.HasPrefix(text, prefix) {
			return false
		}
	}
	return text != ""
}

// parseHunkHeader returns the start lines of "@@ -a,b +c,d @@".
func parseHunkHeader(header string) (int, int) {
	fields := strings.Fields(header)
	if len(fields) < 3 {
		return 1, 1
	}
	return parseStart(fields[1]), parseStart(fields[2])
}

// parseStart parses "-a,b" or "+c" into a.
func parseStart(field string) int {
	field = strings.TrimLeft(field, "+-")
	start, _, _ := strings.Cut(field, ",")
	n, err := strconv.Atoi(start)
	if err != nil {
		return 1
	}
	return n
}

// Rows pairs deleted and added lines of a hunk for a side-by-side view.
func (h Hunk) Rows() []Row {
	var rows []Row
	for i := 0; i < len(h.Lines); {
		if h.Lines[i].Kind == Context {
			rows = append(rows, Row{Left: &h.Lines[i], Right: &h.Lines[i]})
			i++
			continue
		}
		dels, adds := changeBlock(h.Lines, i)
		for k := 0; k < max(len(dels), len(adds)); k++ {
			var row Row
			if k < len(dels) {
				row.Left = &h.Lines[dels[k]]
			}
			if k < len(adds) {
				row.Right = &h.Lines[adds[k]]
			}
			rows = append(rows, row)
		}
		i += len(dels) + len(adds)
	}
	return rows
}

// changeBlock returns the indexes of a block of deleted lines followed by added lines starting at i.
func changeBlock(lines []Line, i int) (dels, adds []int) {
	for ; i < len(lines) && lines[i].Kind == Deleted; i++ {
		dels = append(dels, i)
	}
	for ; i < len(lines) && lines[i].Kind == Added; i++ {
		adds = append(adds, i)
	}
	return dels, adds
}

const (
	// maxIntraLineBytes is the longest line that gets intra-line spans; longer ones
	// (minified code, data) are not even tokenized.
	maxIntraLineBytes = 4096
	// maxIntraLineCells bounds the LCS table of one line pair.
	maxIntraLineCells = 250_000
	// maxDiffIntraLineCells bounds the LCS work of a whole diff: the diff comes from the
	// VM, and lines beyond it are shown without intra-line spans.
	maxDiffIntraLineCells = 20_000_000
)

// highlightChanges computes intra-line spans for paired deleted/added lines while budget
// (LCS table cells) lasts.
func highlightChanges(h *Hunk, budget *int) {
	for i := 0; i < len(h.Lines) && *budget > 0; {
		if h.Lines[i].Kind == Context {
			i++
			continue
		}
		dels, adds := changeBlock(h.Lines, i)
		for k := 0; k < min(len(dels), len(adds)) && *budget > 0; k++ {
			a, b := &h.Lines[dels[k]], &h.Lines[adds[k]]
			var cells int
			a.Changed, b.Changed, cells = intraLine(a.Text, b.Text)
			*budget -= cells
		}
		i += max(len(dels)+len(adds), 1)
	}
}

// IntraLine returns the changed byte spans of a and b based on a token-level LCS.
// Lines that differ almost completely get no spans (the whole line is the change).
func IntraLine(a, b string) ([]Span, []Span) {
	spansA, spansB, _ := intraLine(a, b)
	return spansA, spansB
}

// intraLine is IntraLine that also returns its work: the bytes tokenized plus the cells
// of the LCS table.
func intraLine(a, b string) (spansA, spansB []Span, cells int) {
	if len(a) > maxIntraLineBytes || len(b) > maxIntraLineBytes {
		return nil, nil, 0 // Not worth tokenizing; whole-line highlight is enough.
	}
	ta, tb := tokenize(a), tokenize(b)
	cells = len(a) + len(b)
	if (len(ta)+1)*(len(tb)+1) > maxIntraLineCells {
		return nil, nil, cells // Too expensive; whole-line highlight is enough.
	}
	cells += (len(ta) + 1) * (len(tb) + 1)

	keepA, keepB := lcs(ta, tb)
	spansA, changedA := spans(ta, keepA)
	spansB, changedB := spans(tb, keepB)

	// Mostly rewritten lines: intra-line highlight would only add noise.
	if changedA > len(a)*7/10 && changedB > len(b)*7/10 {
		return nil, nil, cells
	}
	return spansA, spansB, cells
}

// token is a word, a run of whitespace or a single punctuation character.
type token struct {
	text       string
	start, end int
}

// tokenize splits s into tokens with their byte offsets.
func tokenize(s string) []token {
	var tokens []token
	class := func(r rune) int {
		switch {
		case r == ' ' || r == '\t':
			return 1
		case r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r > 127:
			return 2
		default:
			return 3
		}
	}

	start, prev := 0, -1
	for i, r := range s {
		c := class(r)
		if i > start && (c != prev || c == 3) {
			tokens = append(tokens, token{text: s[start:i], start: start, end: i})
			start = i
		}
		prev = c
	}
	if start < len(s) {
		tokens = append(tokens, token{text: s[start:], start: start, end: len(s)})
	}
	return tokens
}

// lcs marks the tokens of a and b that belong to a longest common subsequence.
func lcs(a, b []token) ([]bool, []bool) {
	n, m := len(a), len(b)
	table := make([][]int, n+1)
	for i := range table {
		table[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i].text == b[j].text {
				table[i][j] = table[i+1][j+1] + 1
			} else {
				table[i][j] = max(table[i+1][j], table[i][j+1])
			}
		}
	}

	keepA, keepB := make([]bool, n), make([]bool, m)
	for i, j := 0, 0; i < n && j < m; {
		switch {
		case a[i].text == b[j].text:
			keepA[i], keepB[j] = true, true
			i++
			j++
		case table[i+1][j] >= table[i][j+1]:
			i++
		default:
			j++
		}
	}
	return keepA, keepB
}

// spans merges adjacent changed tokens into spans and returns the changed byte count.
func spans(tokens []token, keep []bool) ([]Span, int) {
	var (
		out     []Span
		changed int
	)
	for i, t := range tokens {
		if keep[i] {
			continue
		}
		changed += t.end - t.start
		if len(out) > 0 && out[len(out)-1].End == t.start {
			out[len(out)-1].End = t.end
			continue
		}
		out = append(out, Span{Start: t.start, End: t.end})
	}
	return out, changed
}
