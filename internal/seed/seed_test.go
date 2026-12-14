package seed

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEncodeDecode(t *testing.T) {
	in := &Seed{
		Version:        Version,
		Hostname:       "kastl-proj",
		User:           "dev",
		Env:            []string{"PATH=/usr/bin", "A=b c"},
		AuthorizedKeys: []string{"ssh-ed25519 AAAA test"},
		Network:        true,
		ForwardPorts:   []int{22, 8080},
		Mounts:         []Mount{{Tag: MountTag(0), Target: "/home/dev/.claude", ReadOnly: true}},
	}

	data, err := Encode(in)
	require.NoError(t, err)
	assert.Zero(t, len(data)%blockSize)

	out, err := Decode(bytes.NewReader(data))
	require.NoError(t, err)
	assert.Equal(t, in, out)
}

func TestDecodeErrors(t *testing.T) {
	tests := []struct {
		name  string
		input []byte
		want  string
	}{
		{name: "empty", input: make([]byte, blockSize), want: "empty"},
		{name: "garbage", input: []byte("{nope"), want: "decode seed"},
		{name: "wrong version", input: []byte(`{"version": 99}`), want: "unsupported seed version"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Decode(bytes.NewReader(tt.input))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestVsockPort(t *testing.T) {
	assert.Equal(t, uint32(65536+22), VsockPort(22))
}

func TestIsTZif(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want bool
	}{
		{name: "zoneinfo", data: []byte("TZif2..."), want: true},
		{name: "empty", data: nil, want: false},
		{name: "other content", data: []byte("hello"), want: false},
		{name: "too large", data: append([]byte("TZif"), make([]byte, MaxTZifSize)...), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsTZif(tt.data))
		})
	}
}
