package image

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseInspect(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantUser string
		wantEnv  []string
		wantErr  bool
	}{
		{
			name:     "user and env",
			input:    `[{"Config": {"User": "dev", "Env": ["PATH=/usr/bin", "GOPATH=/go"]}}]`,
			wantUser: "dev",
			wantEnv:  []string{"PATH=/usr/bin", "GOPATH=/go"},
		},
		{name: "empty list", input: `[]`, wantErr: true},
		{name: "invalid json", input: `{`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, err := parseInspect("img", []byte(tt.input))
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "img", info.Image)
			assert.Equal(t, tt.wantUser, info.User)
			assert.Equal(t, tt.wantEnv, info.Env)
		})
	}
}

func TestCheckStatic(t *testing.T) {
	// The test binary itself is built by the toolchain; just ensure it can be inspected.
	self, err := os.Executable()
	require.NoError(t, err)
	_ = CheckStatic(self)

	notELF := filepath.Join(t.TempDir(), "x")
	require.NoError(t, os.WriteFile(notELF, []byte("#!/bin/sh\n"), 0o755))
	assert.Error(t, CheckStatic(notELF))
}

func TestEnsureKernelConfigured(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vmlinux")
	require.NoError(t, os.WriteFile(path, []byte("k"), 0o644))

	got, err := EnsureKernel(path)
	require.NoError(t, err)
	assert.Equal(t, path, got)

	_, err = EnsureKernel(path + ".missing")
	assert.Error(t, err)
}

func TestParsePasswd(t *testing.T) {
	content := "root:x:0:0:root:/root:/bin/sh\n" +
		"dev:x:1000:1000:dev:/home/dev:/bin/bash\n" +
		"# comment\n" +
		"broken:x:abc:1::/:\n" +
		"short:x\n"

	users := ParsePasswd(content)
	assert.Len(t, users, 2)
	assert.Equal(t, 0, users["root"].UID)
	assert.Equal(t, 1000, users["dev"].UID)
	assert.Equal(t, 1000, users["dev"].GID)
}
