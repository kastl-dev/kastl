package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/seed"
)

func TestDefaultMountName(t *testing.T) {
	for dir, want := range map[string]string{
		"/refs/docs":                              "docs",
		"/refs/Ref Docs":                          "ref-docs",
		"/refs/__init__":                          "init",
		"/refs/ÄÖÜ":                               "mount",
		"/refs/" + strings.Repeat("ab", 20):       strings.Repeat("ab", 16),
		"/refs/" + strings.Repeat("a", 31) + "-b": strings.Repeat("a", 31),
	} {
		got := defaultMountName(dir)
		assert.Equal(t, want, got, dir)
		assert.NoError(t, seed.ValidateRuntimeMountName(got), dir)
	}
}

func TestUIMountCommands(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	vm := inventory.VM{Name: "proj", Workspace: dir}
	backend := uiBackend{self: "/bin/kastl"}

	tests := []struct {
		name         string
		source, mnt  string
		wantArgs     []string
		wantErrorMsg string
	}{
		{name: "absolute", source: "/srv/refs/", wantArgs: []string{"--vm", "proj", "mount", "/srv/refs"}},
		{name: "home", source: " ~/refs ", mnt: "docs",
			wantArgs: []string{"--vm", "proj", "mount", "--name=docs", filepath.Join(home, "refs")}},
		{name: "home itself", source: "~", wantArgs: []string{"--vm", "proj", "mount", home}},
		{name: "relative", source: "refs", wantErrorMsg: "not an absolute path"},
		{name: "other user", source: "~root/x", wantErrorMsg: "not an absolute path"},
		{name: "flag-like name", source: "/srv", mnt: "--force", wantErrorMsg: "name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, err := backend.MountCommand(vm, tt.source, tt.mnt)
			if tt.wantErrorMsg != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrorMsg)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantArgs, cmd.Args[1:])
			assert.Equal(t, dir, cmd.Dir)
		})
	}

	cmd, err := backend.UnmountCommand(vm, "docs", true)
	require.NoError(t, err)
	assert.Equal(t, []string{"--vm", "proj", "unmount", "--force", "docs"}, cmd.Args[1:])
	cmd, err = backend.UnmountCommand(vm, "docs", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"--vm", "proj", "unmount", "docs"}, cmd.Args[1:])
	_, err = backend.UnmountCommand(vm, "-f", false)
	require.Error(t, err)
	_, err = backend.MountCommand(inventory.VM{Name: "x"}, "/srv", "")
	require.Error(t, err)
}
