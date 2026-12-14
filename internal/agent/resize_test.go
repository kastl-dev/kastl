package agent

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// superblock returns a synthetic ext4 superblock.
func superblock(magic uint16, logBlockSize, blocksLo, incompat, blocksHi uint32) []byte {
	data := make([]byte, ext4SuperblockSize)
	le := binary.LittleEndian
	le.PutUint32(data[0x04:], blocksLo)
	le.PutUint32(data[0x18:], logBlockSize)
	le.PutUint16(data[0x38:], magic)
	le.PutUint32(data[0x60:], incompat)
	le.PutUint32(data[0x150:], blocksHi)
	return data
}

func TestParseExt4Superblock(t *testing.T) {
	tests := []struct {
		name    string
		data    []byte
		want    ext4Superblock
		wantErr string
	}{
		{name: "4k", data: superblock(ext4Magic, 2, 1000, 0, 0), want: ext4Superblock{Blocks: 1000, BlockSize: 4096}},
		{name: "1k", data: superblock(ext4Magic, 0, 7, 0, 0), want: ext4Superblock{Blocks: 7, BlockSize: 1024}},
		{name: "64bit uses high word", data: superblock(ext4Magic, 2, 5, ext4Incompat64Bit, 1), want: ext4Superblock{Blocks: 1<<32 | 5, BlockSize: 4096}},
		{name: "high word ignored without 64bit", data: superblock(ext4Magic, 2, 5, 0, 1), want: ext4Superblock{Blocks: 5, BlockSize: 4096}},
		{name: "bad magic", data: superblock(0x1234, 2, 5, 0, 0), wantErr: "no ext4 superblock"},
		{name: "bad block size", data: superblock(ext4Magic, 7, 5, 0, 0), wantErr: "invalid block size"},
		{name: "short", data: make([]byte, 100), wantErr: "too short"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseExt4Superblock(tt.data)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestParseExt4SuperblockMkfs parses the superblock of a real image, as the host creates
// the data disk (state.EnsureDataDisk).
func TestParseExt4SuperblockMkfs(t *testing.T) {
	_, err := exec.LookPath("mkfs.ext4")
	if err != nil {
		t.Skip("mkfs.ext4 not installed")
	}
	path := filepath.Join(t.TempDir(), "data.img")
	out, err := exec.Command("mkfs.ext4", "-q", "-F", path, "65536k").CombinedOutput()
	require.NoError(t, err, string(out))

	file, err := os.Open(path)
	require.NoError(t, err)
	defer file.Close()
	data := make([]byte, ext4SuperblockSize)
	_, err = file.ReadAt(data, ext4SuperblockOffset)
	require.NoError(t, err)

	sb, err := parseExt4Superblock(data)
	require.NoError(t, err)
	assert.Equal(t, uint64(64<<20), sb.Blocks*sb.BlockSize)
}
