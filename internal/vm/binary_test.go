package vm

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/embedded"
)

func TestEnsureBinaryOverride(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "ch")
	require.NoError(t, os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755))
	notExe := filepath.Join(dir, "plain")
	require.NoError(t, os.WriteFile(notExe, []byte("x"), 0o644))

	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{name: "executable", value: exe},
		{name: "not executable", value: notExe, wantErr: true},
		{name: "missing", value: filepath.Join(dir, "missing"), wantErr: true},
		{name: "directory", value: dir, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(BinaryEnv, tt.value)
			got, err := EnsureBinary()
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.value, got)
		})
	}
}

func TestEnsureBinaryWithoutEmbedded(t *testing.T) {
	t.Setenv(BinaryEnv, "")
	_, err := EnsureBinary()
	if err == nil {
		t.Skip("built with embedded assets")
	}
	assert.ErrorIs(t, err, embedded.ErrNotEmbedded)
}
