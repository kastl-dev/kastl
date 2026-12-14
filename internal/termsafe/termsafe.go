// Package termsafe neutralizes untrusted text before it is written to a terminal.
//
// Content from the VM (file contents, commit messages, paths) may contain terminal
// control sequences that could rewrite the screen (hide changes during a review),
// set the window title or write to the clipboard (OSC 52). It may also contain
// bidirectional control characters that make code look different from what it is
// ("Trojan Source"). Such characters are replaced with visible placeholders.
package termsafe

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// String returns s with control characters replaced by visible placeholders.
// Tabs are kept; use Line for single-line fields where tabs should be visible too.
func String(s string) string {
	return sanitize(s, true)
}

// Line is like String but also replaces tabs, for single-line fields such as paths.
func Line(s string) string {
	return sanitize(s, false)
}

// sanitize replaces unsafe runes. Invalid UTF-8 is replaced with U+FFFD.
func sanitize(s string, keepTab bool) string {
	if isSafe(s, keepTab) {
		return s
	}

	var sb strings.Builder
	sb.Grow(len(s) + 8)
	for i, w := 0, 0; i < len(s); i += w {
		r, size := utf8.DecodeRuneInString(s[i:])
		w = size
		if r == utf8.RuneError && size == 1 {
			sb.WriteRune(utf8.RuneError)
			continue
		}
		sb.WriteString(replacement(r, keepTab))
	}
	return sb.String()
}

// isSafe reports whether s needs no replacement (fast path).
func isSafe(s string, keepTab bool) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if replacement(r, keepTab) != string(r) {
			return false
		}
	}
	return true
}

// replacement returns the visible form of r, or r itself if it is safe.
func replacement(r rune, keepTab bool) string {
	switch {
	case r == '\t' && keepTab:
		return "\t"
	case r < 0x20:
		// C0 controls map to the Unicode control pictures block (␀ … ␟).
		return string(rune(0x2400 + r))
	case r == 0x7f:
		return "␡"
	case r >= 0x80 && r <= 0x9f:
		// C1 controls (e.g. U+009B CSI) are interpreted by some terminals.
		return fmt.Sprintf("⟨U+%04X⟩", r)
	case isBidiControl(r), isInvisible(r):
		return fmt.Sprintf("⟨U+%04X⟩", r)
	default:
		return string(r)
	}
}

// isBidiControl reports whether r is a bidirectional formatting character.
func isBidiControl(r rune) bool {
	return r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r == 0x200e || r == 0x200f || r == 0x061c
}

// isInvisible reports whether r renders as nothing, as blank space or as a line break
// although a reviewer would not notice it: all format characters (Cf: zero-width
// characters, the word joiner, invisible operators, the byte order mark, the soft hyphen,
// interlinear annotation characters, tag characters …), the other default-ignorable code
// points (Hangul fillers like U+3164, which are valid in identifiers: "const {a,ㅤ}"),
// variation selectors (used to hide payloads in seemingly empty strings), Unicode line and
// paragraph separators and the blank braille pattern. They allow code and identifiers that
// look equal but differ.
func isInvisible(r rune) bool {
	switch {
	case r < 0x80:
		return false // Fast path; ASCII is handled by the caller.
	case r == 0x2028, r == 0x2029, r == 0x2800:
		return true
	default:
		return unicode.In(r, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
	}
}
