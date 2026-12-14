package termsafe

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriter(t *testing.T) {
	tests := []struct {
		name   string
		writes []string
		want   string
	}{
		{name: "plain lines", writes: []string{"a\nb\n"}, want: "a\nb\n"},
		{name: "line split over writes", writes: []string{"ab", "c\nd", "e\n"}, want: "abc\nde\n"},
		{name: "partial line on close", writes: []string{"x\ny"}, want: "x\ny\n"},
		{name: "escape sequences", writes: []string{"\x1b]52;c;ZXZpbA==\x07\n"}, want: "␛]52;c;ZXZpbA==␇\n"},
		{name: "crlf", writes: []string{"a\r\nb\r", "\n"}, want: "a\nb\n"},
		{name: "carriage return overwrite", writes: []string{"safe\rEVIL\n"}, want: "safe␍EVIL\n"},
		{name: "escape split over writes", writes: []string{"a\x1b", "[2Jb\n"}, want: "a␛[2Jb\n"},
		{name: "tab kept", writes: []string{"\tx\n"}, want: "\tx\n"},
		{name: "empty", writes: nil, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			w := NewWriter(&out)
			for _, s := range tt.writes {
				n, err := w.Write([]byte(s))
				require.NoError(t, err)
				assert.Equal(t, len(s), n)
			}
			require.NoError(t, w.Close())
			assert.Equal(t, tt.want, out.String())
		})
	}
}

func TestWriterLongLine(t *testing.T) {
	var out bytes.Buffer
	w := NewWriter(&out)
	long := strings.Repeat("x", maxLineLength+10)
	_, err := w.Write([]byte(long))
	require.NoError(t, err)
	assert.Equal(t, maxLineLength, out.Len())
	require.NoError(t, w.Close())
	assert.Equal(t, long+"\n", out.String())
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestWriterError(t *testing.T) {
	w := NewWriter(failingWriter{})
	_, err := w.Write([]byte("a\n"))
	require.Error(t, err)

	w = NewWriter(failingWriter{})
	_, err = w.Write([]byte("partial"))
	require.NoError(t, err)
	require.Error(t, w.Close())
}
