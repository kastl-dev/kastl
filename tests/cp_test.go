//go:build e2e

package tests

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testCopy copies host files into the running VM with 'kastl cp': a directory tree, a single
// file to an absolute path, an overwrite, several sources, and the refusals (the repository's
// .git, kastl's own directories).
func testCopy(t *testing.T, p *project) {
	src := filepath.Join(t.TempDir(), "tree")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("first\n"), 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(src, "sub", "b file.txt"), []byte("b\n"), 0o644))
	require.NoError(t, os.Symlink("a.txt", filepath.Join(src, "link")))

	// A directory to a missing relative destination becomes it, in the VM repository.
	out := p.Kastl("cp", src, "copied")
	assert.Contains(t, out, "Copied 2 files")
	assert.Equal(t, "first", p.Exec("cat copied/a.txt"))
	assert.Equal(t, "b", p.Exec("cat 'copied/sub/b file.txt'"))
	assert.Equal(t, "a.txt", p.Exec("readlink copied/link"))
	assert.Equal(t, "640", p.Exec("stat -c %a copied/a.txt"))
	assert.Equal(t, p.Exec("id -un"), p.Exec("stat -c %U copied/a.txt"), "owned by the login user")

	// A single file to an absolute directory, then overwritten.
	file := filepath.Join(src, "a.txt")
	p.Kastl("cp", file, "/tmp/")
	assert.Equal(t, "first", p.Exec("cat /tmp/a.txt"))
	require.NoError(t, os.WriteFile(file, []byte("second\n"), 0o640))
	p.Kastl("cp", file, "/tmp/a.txt")
	assert.Equal(t, "second", p.Exec("cat /tmp/a.txt"))

	// Several sources into a directory that is created.
	p.Kastl("cp", file, filepath.Join(src, "sub"), "many/")
	assert.Equal(t, "a.txt\nsub", p.Exec("ls many"))

	// A source that is a symlink is copied as a link, never what it points to; -L copies
	// its target.
	outside := filepath.Join(t.TempDir(), "outside.txt")
	require.NoError(t, os.WriteFile(outside, []byte("outside\n"), 0o644))
	pointer := filepath.Join(src, "pointer")
	require.NoError(t, os.Symlink(outside, pointer))
	out = p.Kastl("cp", pointer, "/tmp/pointer")
	assert.Contains(t, out, "is a symlink: copied as a link (-L copies its target)")
	assert.Equal(t, outside, p.Exec("readlink /tmp/pointer"))
	_, err := p.ExecErr("cat /tmp/pointer")
	require.Error(t, err, "the content stayed on the host")
	p.Kastl("cp", "-L", pointer, "/tmp/pointer")
	assert.Equal(t, "outside", p.Exec("test ! -L /tmp/pointer && cat /tmp/pointer"))

	// Refused: the repository's .git, and kastl's own directories on the host.
	out, err = p.KastlErr("cp", file, ".git/hooks/post-checkout")
	require.Error(t, err)
	assert.Contains(t, out, "repository's .git")
	_, err = p.ExecErr("test -e .git/hooks/post-checkout")
	assert.Error(t, err)

	out, err = p.KastlErr("cp", p.DataDir(), "/tmp/")
	require.Error(t, err)
	assert.Contains(t, out, "kastl's own directory")
	_, err = p.ExecErr("test -e /tmp/" + filepath.Base(p.DataDir()))
	assert.Error(t, err)
}
