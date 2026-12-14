package review

import (
	"context"
	"strconv"
	"strings"

	"github.com/kastl-dev/kastl/internal/termsafe"
)

// ANSI styles for the plain-text output of log and diff. They are added after the
// untrusted text has been neutralized, so the guest cannot inject sequences of its own.
const (
	styleReset  = "\x1b[0m"
	styleBold   = "\x1b[1m"
	styleDim    = "\x1b[2m"
	styleRed    = "\x1b[31m"
	styleGreen  = "\x1b[32m"
	styleYellow = "\x1b[33m"
	styleCyan   = "\x1b[36m"
)

// logSeparator separates the fields of a log line. Commit messages and ref names cannot
// contain NUL bytes, so the graph prefix and the fields are unambiguous.
const logSeparator = "\x00"

// LogGraph returns "git log --graph" output of Base..Head for RenderLog.
func (s Source) LogGraph(ctx context.Context) (string, error) {
	const format = "--format=%x00%h%x00%D%x00%s" // %x00 is logSeparator.
	return s.git(ctx, "log", "--graph", "--no-color", "--no-show-signature", format, s.Base+".."+s.Head, "--")
}

// UnifiedDiff returns the diff of all changes (Base...Head) for RenderDiff, or the
// diffstat for RenderStat if stat is set.
func (s Source) UnifiedDiff(ctx context.Context, stat bool) (string, error) {
	revs, err := s.Range(ctx, "")
	if err != nil {
		return "", err
	}
	args := diffArgs("-M")
	if stat {
		args = append(args, "--stat")
	}
	args = append(args, revs...)
	return s.git(ctx, append(args, "--")...)
}

// RenderLog formats LogGraph output for a terminal: every line is neutralized with
// termsafe, colors are added only if color is set.
func RenderLog(raw string, color bool) string {
	var sb strings.Builder
	for _, line := range splitLines(raw) {
		fields := strings.SplitN(line, logSeparator, 4)
		if len(fields) != 4 {
			// Graph-only line such as "|\".
			sb.WriteString(termsafe.Line(line) + "\n")
			continue
		}

		graph, hash, refs, subject := fields[0], fields[1], fields[2], fields[3]
		sb.WriteString(termsafe.Line(graph))
		sb.WriteString(paint(color, styleYellow, termsafe.Line(hash)))
		if refs != "" {
			sb.WriteString(" " + paint(color, styleCyan, "("+termsafe.Line(refs)+")"))
		}
		sb.WriteString(" " + termsafe.Line(subject) + "\n")
	}
	return sb.String()
}

// RenderDiff formats unified diff output for a terminal. Each line is neutralized with
// termsafe; hunk lengths from the "@@" headers decide which lines are content, so a
// changed line starting with "++" is never mistaken for a file header.
func RenderDiff(raw string, color bool) string {
	var (
		sb               strings.Builder
		oldLeft, newLeft int
	)
	for _, line := range splitLines(raw) {
		text := termsafe.String(line)
		if oldLeft > 0 || newLeft > 0 {
			switch {
			case strings.HasPrefix(line, "+"):
				newLeft--
				text = paint(color, styleGreen, text)
			case strings.HasPrefix(line, "-"):
				oldLeft--
				text = paint(color, styleRed, text)
			case strings.HasPrefix(line, `\`):
				text = paint(color, styleDim, text)
			default:
				oldLeft--
				newLeft--
			}
			sb.WriteString(text + "\n")
			continue
		}

		switch {
		case strings.HasPrefix(line, "@@ "):
			oldLeft, newLeft = parseHunkLengths(line)
			text = paintHunkHeader(color, line)
		case strings.HasPrefix(line, `\`):
			text = paint(color, styleDim, text)
		default:
			text = paint(color, styleBold, text)
		}
		sb.WriteString(text + "\n")
	}
	return sb.String()
}

// RenderStat formats "git diff --stat" output for a terminal: every line is neutralized
// with termsafe, the trailing +/- bar of file lines is colored.
func RenderStat(raw string, color bool) string {
	var sb strings.Builder
	for _, line := range splitLines(raw) {
		text := termsafe.Line(line)
		bar := text[strings.LastIndex(text, " ")+1:]
		if color && strings.Contains(text, " | ") && bar != "" && strings.Trim(bar, "+-") == "" {
			adds := strings.Count(bar, "+")
			text = text[:len(text)-len(bar)] + paint(true, styleGreen, bar[:adds]) + paint(true, styleRed, bar[adds:])
		}
		sb.WriteString(text + "\n")
	}
	return sb.String()
}

// paintHunkHeader colors the "@@ -a,b +c,d @@" part; the function context after it comes
// from file content and stays uncolored.
func paintHunkHeader(color bool, line string) string {
	end := strings.Index(line[2:], "@@")
	if end < 0 {
		return paint(color, styleCyan, termsafe.String(line))
	}
	end += 4
	return paint(color, styleCyan, termsafe.String(line[:end])) + termsafe.String(line[end:])
}

// parseHunkLengths returns the line counts of "@@ -a,b +c,d @@"; a missing count means 1.
func parseHunkLengths(header string) (int, int) {
	fields := strings.Fields(header)
	if len(fields) < 3 {
		return 0, 0
	}
	return parseLength(fields[1]), parseLength(fields[2])
}

// parseLength parses the count of "-a,b" or "+c" (1 if omitted, 0 if invalid).
func parseLength(field string) int {
	_, count, found := strings.Cut(field, ",")
	if !found {
		return 1
	}
	n, err := strconv.Atoi(count)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// paint wraps text in an ANSI style if color is set.
func paint(color bool, style, text string) string {
	if !color || text == "" {
		return text
	}
	return style + text + styleReset
}

// splitLines splits git output into lines without the trailing empty line.
func splitLines(raw string) []string {
	raw = strings.TrimSuffix(raw, "\n")
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\n")
}
