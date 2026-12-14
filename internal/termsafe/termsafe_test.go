package termsafe

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestString(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "plain text unchanged", input: "func main() {}", want: "func main() {}"},
		{name: "unicode unchanged", input: "Grüße – 日本", want: "Grüße – 日本"},
		{name: "tab kept", input: "\tx := 1", want: "\tx := 1"},
		{name: "clear screen", input: "a\x1b[2Jb", want: "a␛[2Jb"},
		{name: "clipboard write (OSC 52)", input: "\x1b]52;c;ZXZpbA==\x07", want: "␛]52;c;ZXZpbA==␇"},
		{name: "carriage return overwrite", input: "safe\rEVIL", want: "safe␍EVIL"},
		{name: "newline in single field", input: "a\nb", want: "a␊b"},
		{name: "delete", input: "a\x7fb", want: "a␡b"},
		{name: "c1 csi", input: "a\u009b2Jb", want: "a⟨U+009B⟩2Jb"},
		{name: "trojan source bidi", input: "if admin \u202e{ ", want: "if admin ⟨U+202E⟩{ "},
		{name: "invalid utf-8", input: "a\xffb", want: "a�b"},
		{name: "zero width space", input: "ad\u200bmin", want: "ad⟨U+200B⟩min"},
		{name: "byte order mark", input: "\ufeffx", want: "⟨U+FEFF⟩x"},
		{name: "line separator", input: "a\u2028b", want: "a⟨U+2028⟩b"},
		{name: "tag character", input: "a\U000E0041b", want: "a⟨U+E0041⟩b"},
		{name: "hangul filler identifier", input: "const {timeout,ㅤ} = q", want: "const {timeout,⟨U+3164⟩} = q"},
		{name: "halfwidth hangul filler", input: "aﾠb", want: "a⟨U+FFA0⟩b"},
		{name: "hangul choseong filler", input: "aᅟb", want: "a⟨U+115F⟩b"},
		{name: "invisible operator", input: "a\u2062b", want: "a⟨U+2062⟩b"},
		{name: "deprecated format", input: "a\u206ab", want: "a⟨U+206A⟩b"},
		{name: "soft hyphen", input: "ad\u00admin", want: "ad⟨U+00AD⟩min"},
		{name: "combining grapheme joiner", input: "a͏b", want: "a⟨U+034F⟩b"},
		{name: "mongolian vowel separator", input: "a\u180eb", want: "a⟨U+180E⟩b"},
		{name: "variation selector", input: "\"︀️\"", want: "\"⟨U+FE00⟩⟨U+FE0F⟩\""},
		{name: "variation selector supplement", input: "\"\U000E0100\"", want: "\"⟨U+E0100⟩\""},
		{name: "braille blank", input: "a⠀b", want: "a⟨U+2800⟩b"},
		{name: "visible non-ascii stays", input: "ä€日本ㅎ😀", want: "ä€日本ㅎ😀"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := String(tt.input)
			assert.Equal(t, tt.want, got)
			assert.NotContains(t, got, "\x1b")
		})
	}
}

func TestLine(t *testing.T) {
	assert.Equal(t, "a␉b", Line("a\tb"))
	assert.Equal(t, "dir/file.go", Line("dir/file.go"))
	assert.False(t, strings.ContainsAny(Line("x\x1b\n\r\t"), "\x1b\n\r\t"))
}
