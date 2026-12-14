package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShellTarget(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	tests := []struct {
		name    string
		vm      string
		vmFlag  string
		wantErr string
	}{
		{name: "path traversal", vm: "../etc", wantErr: "invalid name"},
		{name: "unknown VM", vm: "nope", wantErr: "not running"},
		{name: "name and --vm differ", vm: "one", vmFlag: "other", wantErr: "give only one"},
		{name: "same name and --vm", vm: "nope", vmFlag: "nope", wantErr: "not running"},
		{name: "--vm only", vmFlag: "nope", wantErr: "not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := shellTarget(tt.vm, tt.vmFlag)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestClaudeCommand(t *testing.T) {
	// The remote command runs with a PATH of only fake tools: no real claude or tmux.
	// stdin is not a terminal in tests, so claude runs directly even with tmux present.
	tests := []struct {
		name     string
		tools    []string
		useTmux  bool
		repo     string
		args     []string
		wantOut  string
		wantErr  string
		wantCode int
	}{
		{name: "no args", tools: []string{"claude"}, useTmux: true, wantOut: "claude in repo:\n"},
		{
			name: "args are passed verbatim", tools: []string{"claude"}, useTmux: true,
			args: []string{"--continue", "a b", `it's "$HOME"`}, wantOut: "claude in repo: [--continue] [a b] [it's \"$HOME\"]\n",
		},
		{
			name: "no terminal, no tmux session", tools: []string{"claude", "tmux"}, useTmux: true,
			args: []string{"-p"}, wantOut: "claude in repo: [-p]\n",
		},
		{name: "without tmux", tools: []string{"claude", "tmux"}, args: []string{"x"}, wantOut: "claude in repo: [x]\n"},
		{name: "claude missing", useTmux: true, wantErr: "claude is not installed in the VM", wantCode: 127},
		{name: "repository missing", tools: []string{"claude"}, repo: "gone", wantCode: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			repo := filepath.Join(dir, "repo")
			require.NoError(t, os.Mkdir(bin, 0o755))
			require.NoError(t, os.Mkdir(repo, 0o755))
			require.NoError(t, os.Symlink("/bin/sh", filepath.Join(bin, "sh")))
			for _, tool := range test.tools {
				fake := "#!/bin/sh\nprintf '%s in %s:' " + tool + " \"${PWD##*/}\"\nfor a; do printf ' [%s]' \"$a\"; done\necho\n"
				require.NoError(t, os.WriteFile(filepath.Join(bin, tool), []byte(fake), 0o755))
			}
			repoPath := repo
			if test.repo != "" {
				repoPath = filepath.Join(dir, test.repo)
			}

			cmd := exec.Command("/bin/sh", "-c", claudeCommand(repoPath, test.useTmux, test.args))
			cmd.Env = []string{"PATH=" + bin}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()

			if test.wantCode != 0 {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				assert.Equal(t, test.wantCode, exitErr.ExitCode())
				assert.Contains(t, stderr.String(), test.wantErr)
				return
			}
			require.NoError(t, err, stderr.String())
			assert.Equal(t, test.wantOut, stdout.String())
		})
	}
}
