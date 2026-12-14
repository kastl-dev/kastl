package image

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/gitsync"
	"github.com/kastl-dev/kastl/internal/seed"
)

// TestNoPushHelper runs git push, fetch and pull against the origin remote of the guest
// repository with the helper installed under its guest name.
func TestNoPushHelper(t *testing.T) {
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, filepath.Base(seed.NoPushHelperPath)), []byte(NoPushHelper), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	repo := t.TempDir()
	git := func(args ...string) (string, error) {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"commit", "-q", "--allow-empty", "-m", "vm work"},
		{"remote", "add", "origin", gitsync.GuestOriginURL},
		{"config", "push.default", "current"},
	} {
		out, err := git(args...)
		require.NoError(t, err, "git %v: %s", args, out)
	}

	for _, args := range [][]string{{"push"}, {"push", "-u", "origin", "main"}, {"fetch"}, {"pull"}} {
		out, err := git(args...)
		assert.Error(t, err, "git %v", args)
		assert.Contains(t, out, "nothing is pushed or fetched from here", "git %v", args)
		assert.Contains(t, out, "kastl merge", "git %v", args)
	}
}
