package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/vmfs"
)

func TestRequireNoRepositories(t *testing.T) {
	clean := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(clean, "bin"), 0o755))
	bare := t.TempDir()
	for _, dir := range []string{"mirror.git/objects", "mirror.git/refs"} {
		require.NoError(t, os.MkdirAll(filepath.Join(bare, dir), 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(bare, "mirror.git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))

	tests := []struct {
		name    string
		shares  []vmfs.Share
		wantErr string
	}{
		{name: "clean writable", shares: []vmfs.Share{{Source: clean}}},
		{name: "repository in a read-only share", shares: []vmfs.Share{{Source: bare, ReadOnly: true}}},
		{
			name:    "bare repository in a writable share",
			shares:  []vmfs.Share{{Source: clean}, {Source: bare}},
			wantErr: "contains the Git repository " + filepath.Join(bare, "mirror.git", "HEAD"),
		},
		{name: "missing source", shares: []vmfs.Share{{Source: filepath.Join(clean, "missing")}}, wantErr: "missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := requireNoRepositories(tt.shares)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
	assert.FileExists(t, filepath.Join(bare, "mirror.git", "HEAD"), "nothing is renamed")
}
