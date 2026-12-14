package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRun(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "vmlinux")
	require.NoError(t, os.WriteFile(src, []byte("kernel image"), 0o644))
	out := filepath.Join(dir, "packed")

	require.NoError(t, run([]string{out, src}))
	assert.FileExists(t, filepath.Join(out, "vmlinux.gz"))
	assert.NoFileExists(t, filepath.Join(out, "vmlinux.gz.tmp"))
}

func TestRunErrors(t *testing.T) {
	dir := t.TempDir()

	err := run([]string{dir})
	require.ErrorContains(t, err, "usage")

	err = run([]string{filepath.Join(dir, "packed"), filepath.Join(dir, "missing")})
	require.ErrorContains(t, err, "missing")

	blocker := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o644))
	err = run([]string{filepath.Join(blocker, "packed"), blocker})
	require.ErrorContains(t, err, "create")
}
