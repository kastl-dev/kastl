package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain isolates the tests from the user's local VM overrides in ~/.config/kastl.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "kastl-config-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create config home:", err)
		os.Exit(1)
	}
	err = os.Setenv("XDG_CONFIG_HOME", dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "set XDG_CONFIG_HOME:", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir) // Best effort cleanup of the temporary directory.
	os.Exit(code)
}

func TestDefaultArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		terminal bool
		want     []string
	}{
		{name: "no command in a terminal opens the UI", args: []string{"kastl"}, terminal: true, want: []string{"kastl", "ui"}},
		{name: "no command without terminal prints the help", args: []string{"kastl"}, want: []string{"kastl", "help"}},
		{name: "command is kept", args: []string{"kastl", "start"}, terminal: true, want: []string{"kastl", "start"}},
		{name: "flags are kept", args: []string{"kastl", "--help"}, terminal: true, want: []string{"kastl", "--help"}},
		{
			name: "vm flag in front is kept", args: []string{"kastl", "--vm", "proj", "status"},
			want: []string{"kastl", "--vm", "proj", "status"},
		},
		{
			name: "vm flag after the command moves in front", args: []string{"kastl", "status", "--vm", "proj"},
			want: []string{"kastl", "--vm", "proj", "status"},
		},
		{
			name: "short and = forms", args: []string{"kastl", "fetch", "-v=proj"},
			want: []string{"kastl", "-v=proj", "fetch"},
		},
		{
			name: "arguments after -- are untouched", args: []string{"kastl", "exec", "-v", "proj", "--", "go", "test", "-v", "./..."},
			want: []string{"kastl", "-v", "proj", "exec", "--", "go", "test", "-v", "./..."},
		},
		{
			name: "vm flag without command opens the UI", args: []string{"kastl", "--vm", "proj"}, terminal: true,
			want: []string{"kastl", "--vm", "proj", "ui"},
		},
		{
			name: "vm flag without value is left to grumble", args: []string{"kastl", "status", "--vm"},
			want: []string{"kastl", "status", "--vm"},
		},
		{
			name: "short vm flag after the command", args: []string{"kastl", "stop", "-v", "x"},
			want: []string{"kastl", "-v", "x", "stop"},
		},
		{
			name: "-v of the remote command is not the vm flag", args: []string{"kastl", "exec", "grep", "-v", "foo"},
			want: []string{"kastl", "exec", "grep", "-v", "foo"},
		},
		{
			name: "vm flag before the remote command", args: []string{"kastl", "exec", "--vm", "x", "grep", "-v", "foo"},
			want: []string{"kastl", "--vm", "x", "exec", "grep", "-v", "foo"},
		},
		{
			name: "vm flag in front of exec", args: []string{"kastl", "--vm", "x", "exec", "ls"},
			want: []string{"kastl", "--vm", "x", "exec", "ls"},
		},
		{
			name: "-v after -- belongs to exec", args: []string{"kastl", "exec", "--", "-v", "x"},
			want: []string{"kastl", "exec", "--", "-v", "x"},
		},
		{
			name: "vm flag after a positional argument stays", args: []string{"kastl", "shell", "proj", "--vm", "x"},
			want: []string{"kastl", "shell", "proj", "--vm", "x"},
		},
		{
			name: "vm flag after a command flag", args: []string{"kastl", "destroy", "-f", "--vm", "x"},
			want: []string{"kastl", "--vm", "x", "destroy", "-f"},
		},
		{
			name: "vm flag after a subcommand and its value flag", args: []string{"kastl", "backups", "prune", "-o", "30d", "-v", "x"},
			want: []string{"kastl", "-v", "x", "backups", "prune", "-o", "30d"},
		},
		{
			name: "value flag in = form", args: []string{"kastl", "backups", "prune", "--older-than=30d", "--vm", "x"},
			want: []string{"kastl", "--vm", "x", "backups", "prune", "--older-than=30d"},
		},
		{
			name: "vm flag after an alias", args: []string{"kastl", "rm", "--vm", "x"},
			want: []string{"kastl", "--vm", "x", "rm"},
		},
		{
			name: "unknown command stops the search", args: []string{"kastl", "bogus", "--vm", "x"},
			want: []string{"kastl", "bogus", "--vm", "x"},
		},
	}
	commands := describeCommands(newApp())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, defaultArgs(tt.args, tt.terminal, commands))
		})
	}
}

func TestDefaultArgsFlagValues(t *testing.T) {
	commands := cliCommand{subcommands: map[string]cliCommand{
		"log": {flags: map[string]bool{"-n": true, "--stat": false, "-v": false}},
	}}
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{name: "value of a command flag is skipped", args: []string{"kastl", "log", "-n", "5", "--vm", "x"}, want: []string{"kastl", "--vm", "x", "log", "-n", "5"}},
		{name: "bool flag takes no value", args: []string{"kastl", "log", "--stat", "main", "--vm", "x"}, want: []string{"kastl", "log", "--stat", "main", "--vm", "x"}},
		{name: "a command's own -v wins", args: []string{"kastl", "log", "-v", "main"}, want: []string{"kastl", "log", "-v", "main"}},
		{name: "--vm still works with a command's -v", args: []string{"kastl", "log", "-v", "--vm", "x"}, want: []string{"kastl", "--vm", "x", "log", "-v"}},
		{name: "value flag at the end", args: []string{"kastl", "log", "-n"}, want: []string{"kastl", "log", "-n"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, defaultArgs(tt.args, false, commands))
		})
	}
}

func TestDescribeCommands(t *testing.T) {
	commands := describeCommands(newApp())

	prune, ok := commands.subcommands["backups"].subcommands["prune"]
	require.True(t, ok, "subcommands are found")
	assert.Equal(t, true, prune.flags["-o"], "string flags take a value")
	assert.Equal(t, true, prune.flags["--older-than"])
	assert.Equal(t, false, prune.flags["--all"], "bool flags take no value")
	assert.Contains(t, prune.flags, "--help", "grumble's help flag")

	_, ok = commands.subcommands["rm"]
	assert.True(t, ok, "aliases are found")
	assert.Contains(t, commands.subcommands, "exec")
	assert.Empty(t, commands.flags, "the root has no command flags")

	// A shape that is not a grumble command is ignored instead of panicking.
	into := map[string]cliCommand{}
	describeCommand(reflect.ValueOf(42), into)
	describeCommand(reflect.ValueOf(struct{ Name int }{}), into)
	assert.Empty(t, into)
}

func TestExitCode(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantCode   int
		wantStderr string
	}{
		{name: "success", err: nil, wantCode: 0, wantStderr: ""},
		{name: "error is printed like grumble", err: errors.New("boom"), wantCode: 1, wantStderr: "error: boom\n"},
		{
			name: "wrapped error", err: fmt.Errorf("fetch: %w", errors.New("failed")),
			wantCode: 1, wantStderr: "error: fetch: failed\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			assert.Equal(t, tt.wantCode, exitCode(tt.err, &stderr))
			assert.Equal(t, tt.wantStderr, stderr.String())
		})
	}

	// Guest strings embedded in errors (screen clearing, OSC 52, Trojan Source) never
	// reach the terminal raw.
	var stderr bytes.Buffer
	assert.Equal(t, 1, exitCode(fmt.Errorf("branch %s: failed", "a\x1b[2Jb\x1b]52;c;Zm9v\x07c\u202ed"), &stderr))
	assert.NotContains(t, stderr.String(), "\x1b")
	assert.NotContains(t, stderr.String(), "\x07")
	assert.NotContains(t, stderr.String(), "\u202e")
	assert.Contains(t, stderr.String(), "error: branch a")
}
