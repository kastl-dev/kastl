package agent

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSwapHeader(t *testing.T) {
	const pageSize = 4096
	header := swapHeader(pageSize, 1000)

	require.Len(t, header, pageSize)
	assert.Equal(t, "SWAPSPACE2", string(header[pageSize-10:]))
	assert.Equal(t, uint32(1), binary.LittleEndian.Uint32(header[1024:]), "version")
	assert.Equal(t, uint32(999), binary.LittleEndian.Uint32(header[1028:]), "last page")
	assert.Equal(t, uint32(0), binary.LittleEndian.Uint32(header[1032:]), "bad pages")
	assert.Equal(t, make([]byte, 1024), header[:1024], "boot block stays empty")
}

// fakeZram creates the sysfs attribute and device node of a zram device in temp dirs.
func fakeZram(t *testing.T) (sysBlock, devDir string) {
	t.Helper()
	sysBlock, devDir = t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(sysBlock, zramDevice, "disksize"), "0\n")
	writeTestFile(t, filepath.Join(devDir, zramDevice), "")
	return sysBlock, devDir
}

func TestZramSwapSetup(t *testing.T) {
	const pageSize = 4096
	swapErr := errors.New("swapon failed")

	tests := []struct {
		name        string
		memory      uint64
		withDevice  bool
		withNode    bool
		swapErr     error
		wantErr     error
		wantErrText string
		wantSize    string
	}{
		{
			name:       "half the memory, rounded down to pages",
			memory:     4<<30 + 3*pageSize,
			withDevice: true,
			withNode:   true,
			wantSize:   "2147487744", // 2 GiB + 1 page
		},
		{
			name:    "kernel without zram",
			memory:  4 << 30,
			wantErr: errZramUnavailable,
		},
		{
			name:        "memory too small",
			memory:      zramMinPages * pageSize,
			withDevice:  true,
			withNode:    true,
			wantErrText: "too small",
		},
		{
			name:        "missing device node",
			memory:      4 << 30,
			withDevice:  true,
			wantErrText: "write swap header",
		},
		{
			name:       "swapon fails",
			memory:     4 << 30,
			withDevice: true,
			withNode:   true,
			swapErr:    swapErr,
			wantErr:    swapErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sysBlock, devDir := fakeZram(t)
			if !tt.withDevice {
				require.NoError(t, os.RemoveAll(filepath.Join(sysBlock, zramDevice)))
			}
			if !tt.withNode {
				require.NoError(t, os.Remove(filepath.Join(devDir, zramDevice)))
			}
			var gotPath string
			var gotFlags int
			z := zramSwap{
				sysBlock: sysBlock,
				devDir:   devDir,
				pageSize: pageSize,
				swapon: func(path string, flags int) error {
					gotPath, gotFlags = path, flags
					return tt.swapErr
				},
			}

			err := z.setup(tt.memory)

			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
				return
			case tt.wantErrText != "":
				require.ErrorContains(t, err, tt.wantErrText)
				return
			}
			require.NoError(t, err)

			size, err := os.ReadFile(filepath.Join(sysBlock, zramDevice, "disksize"))
			require.NoError(t, err)
			assert.Equal(t, tt.wantSize, string(size))

			node := filepath.Join(devDir, zramDevice)
			header, err := os.ReadFile(node)
			require.NoError(t, err)
			assert.Equal(t, swapHeader(pageSize, 524289), header)

			assert.Equal(t, node, gotPath)
			assert.Equal(t, 0x8000|100, gotFlags, "preferred priority 100")
		})
	}
}
