package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/state"
)

func testPaths(t *testing.T) state.Paths {
	t.Helper()
	paths := state.Paths{Data: t.TempDir(), Runtime: t.TempDir()}
	return paths
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func TestKeepPreviousLogs(t *testing.T) {
	paths := testPaths(t)
	require.NoError(t, os.WriteFile(paths.DaemonLog(), []byte("daemon 2\n"), 0o600))
	require.NoError(t, os.WriteFile(paths.ConsoleLog(), []byte("console 2\n"), 0o600))
	require.NoError(t, os.WriteFile(paths.PreviousDaemonLog(), []byte("daemon 1\n"), 0o600))
	require.NoError(t, os.WriteFile(paths.PreviousConsoleLog(), []byte("console 1\n"), 0o600))

	require.NoError(t, keepPreviousLogs(paths))
	assert.Equal(t, "daemon 2\n", readFile(t, paths.PreviousDaemonLog()), "the last boot replaces the one before")
	assert.Equal(t, "console 2\n", readFile(t, paths.PreviousConsoleLog()))
	assert.NoFileExists(t, paths.DaemonLog(), "the new boot starts with fresh logs")
	assert.NoFileExists(t, paths.ConsoleLog())
}

func TestKeepPreviousLogsEmptyOrMissing(t *testing.T) {
	paths := testPaths(t)
	require.NoError(t, os.WriteFile(paths.DaemonLog(), nil, 0o600)) // A boot that logged nothing.
	require.NoError(t, os.WriteFile(paths.PreviousDaemonLog(), []byte("daemon 1\n"), 0o600))
	require.NoError(t, os.WriteFile(paths.PreviousConsoleLog(), []byte("console 1\n"), 0o600))

	require.NoError(t, keepPreviousLogs(paths))
	assert.Equal(t, "daemon 1\n", readFile(t, paths.PreviousDaemonLog()), "an empty log does not replace a useful one")
	assert.Equal(t, "console 1\n", readFile(t, paths.PreviousConsoleLog()), "a missing log neither")
	assert.NoFileExists(t, paths.DaemonLog())
}

func TestKeepPreviousLogsSymlink(t *testing.T) {
	paths := testPaths(t)
	target := filepath.Join(t.TempDir(), "elsewhere")
	require.NoError(t, os.WriteFile(target, []byte("not a log\n"), 0o600))
	require.NoError(t, os.Symlink(target, paths.ConsoleLog()))

	require.NoError(t, keepPreviousLogs(paths))
	assert.NoFileExists(t, paths.ConsoleLog(), "the link is removed")
	assert.NoFileExists(t, paths.PreviousConsoleLog(), "and not kept as a log")
	assert.Equal(t, "not a log\n", readFile(t, target), "its target is untouched")
}

func TestKeepPreviousLogsError(t *testing.T) {
	paths := testPaths(t)
	require.NoError(t, os.WriteFile(paths.DaemonLog(), []byte("daemon\n"), 0o600))
	// A directory in the way of the rename.
	require.NoError(t, os.Mkdir(paths.PreviousDaemonLog(), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(paths.PreviousDaemonLog(), "x"), nil, 0o600))

	err := keepPreviousLogs(paths)
	assert.ErrorContains(t, err, "keep "+paths.DaemonLog()+" of the last boot")
}

func TestPrintLogs(t *testing.T) {
	paths := testPaths(t)
	var out bytes.Buffer
	printLogs(&out, paths)
	assert.Empty(t, out.String(), "no logs, no lines")

	require.NoError(t, os.WriteFile(paths.DaemonLog(), []byte("x\n"), 0o600))
	require.NoError(t, os.WriteFile(paths.ConsoleLog(), []byte("x\n"), 0o600))
	require.NoError(t, os.WriteFile(paths.PreviousConsoleLog(), []byte("x\n"), 0o600))
	out.Reset()
	printLogs(&out, paths)
	assert.Equal(t,
		"Logs:      "+paths.DaemonLog()+", "+paths.ConsoleLog()+"\n"+
			"Prev logs: "+paths.PreviousConsoleLog()+"\n",
		out.String())
}
