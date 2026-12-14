package lfstransfer

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteDataLimit(t *testing.T) {
	tests := []struct {
		name    string
		size    int
		wantErr bool
	}{
		{name: "empty", size: 0},
		{name: "maximum", size: maxPacketData},
		{name: "too long", size: maxPacketData + 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			pl := newPktline(strings.NewReader(""), &out)
			err := pl.writeData(make([]byte, tt.size))
			if tt.wantErr {
				assert.ErrorIs(t, err, errPacketTooLong)
				return
			}
			require.NoError(t, err)
			require.NoError(t, pl.writeFlush())

			// The written packet can be read back.
			reader := newPktline(&out, &bytes.Buffer{})
			data, kind, err := reader.read()
			require.NoError(t, err)
			assert.Equal(t, kindData, kind)
			assert.Len(t, data, tt.size)
		})
	}
}

func TestTruncateText(t *testing.T) {
	short := "malformed batch line x"
	assert.Equal(t, short, truncateText(short))

	long := strings.Repeat("ä", maxPacketData)
	got := truncateText(long)
	assert.LessOrEqual(t, len(got)+1, maxPacketData, "text plus newline must fit into a packet")
	assert.True(t, utf8.ValidString(got))
	assert.True(t, strings.HasSuffix(got, "..."))
}
