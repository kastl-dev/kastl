package lfstransfer

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serverEnv makes the test binary act as git-lfs-transfer (see TestMain).
const serverEnv = "LFSTRANSFER_TEST_SERVER"

func TestMain(m *testing.M) {
	if os.Getenv(serverEnv) == "1" {
		err := Serve(os.Stdin, os.Stdout, os.Args[1], Operation(os.Args[2]))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// e2e holds a host repository and a "VM" home reachable through a fake ssh command.
type e2e struct {
	t       *testing.T
	host    string
	vmHome  string
	env     []string
	vmRepo  string
	content []byte
}

// run executes git (or git-lfs via "git lfs") in dir with the test environment.
func (e *e2e) run(dir string, args ...string) string {
	e.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = e.env
	out, err := cmd.CombinedOutput()
	require.NoError(e.t, err, "git %v:\n%s", args, out)
	return string(out)
}

// newE2E sets up the host repo (with an LFS file), the fake ssh and the VM repo.
func newE2E(t *testing.T) *e2e {
	t.Helper()
	_, err := exec.LookPath("git-lfs")
	if err != nil {
		t.Skip("git-lfs not installed")
	}

	root := t.TempDir()
	e := &e2e{t: t, host: filepath.Join(root, "host"), vmHome: filepath.Join(root, "vmhome")}
	bin := filepath.Join(root, "bin")
	for _, dir := range []string{e.host, e.vmHome, bin} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}

	self, err := os.Executable()
	require.NoError(t, err)

	// git-lfs-transfer on the "VM" PATH runs this test binary in server mode.
	transfer := fmt.Sprintf("#!/bin/sh\n%s=1 exec %q \"$@\"\n", serverEnv, self)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git-lfs-transfer"), []byte(transfer), 0o755))

	// Fake ssh: ignore options and host, run the remote command in the VM home.
	ssh := fmt.Sprintf("#!/bin/sh\nfor last; do :; done\ncd %q && PATH=%q:$PATH eval \"$last\"\n", e.vmHome, bin)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o755))

	e.env = append(os.Environ(),
		"HOME="+root,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_SSH_COMMAND="+filepath.Join(bin, "ssh"),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x",
	)

	// Host repository with one LFS file.
	e.run(e.host, "init", "-q", "-b", "main")
	e.run(e.host, "lfs", "install", "--local")
	e.run(e.host, "lfs", "track", "*.bin")
	e.content = bytes.Repeat([]byte("large binary content "), 10000)
	require.NoError(t, os.WriteFile(filepath.Join(e.host, "big.bin"), e.content, 0o644))
	e.run(e.host, "add", ".")
	e.run(e.host, "commit", "-q", "-m", "lfs file")

	// VM repository as created by kastl: non-bare, updateInstead, git-lfs filters.
	e.vmRepo = filepath.Join(e.vmHome, "src", "repo")
	require.NoError(t, os.MkdirAll(e.vmRepo, 0o755))
	e.run(e.vmRepo, "init", "-q", "-b", "main")
	e.run(e.vmRepo, "config", "receive.denyCurrentBranch", "updateInstead")
	e.run(e.vmRepo, "lfs", "install", "--local", "--skip-repo")

	e.run(e.host, "remote", "add", "vm", "fakehost:src/repo")
	e.run(e.host, "config", "lfs.https://fakehost/src/repo.git/info/lfs.locksverify", "false")
	return e
}

func TestGitLFSRoundTrip(t *testing.T) {
	e := newE2E(t)

	// Host -> VM: the pre-push hook uploads the object via git-lfs-transfer.
	out := e.run(e.host, "push", "vm", "main")
	assert.NotContains(t, out, "does not support the Git LFS locking API")

	data, err := os.ReadFile(filepath.Join(e.vmRepo, "big.bin"))
	require.NoError(t, err)
	assert.Equal(t, e.content, data, "the VM checkout must contain the real file, not the pointer")

	// VM -> host: a new LFS file committed in the VM.
	vmContent := bytes.Repeat([]byte("created in the vm "), 5000)
	require.NoError(t, os.WriteFile(filepath.Join(e.vmRepo, "vm.bin"), vmContent, 0o644))
	e.run(e.vmRepo, "add", "vm.bin")
	e.run(e.vmRepo, "commit", "-q", "-m", "vm lfs file")
	pointer := e.run(e.vmRepo, "show", "HEAD:vm.bin")
	require.True(t, strings.HasPrefix(pointer, "version https://git-lfs"), "VM stored a pointer in git")

	e.run(e.host, "fetch", "vm")
	e.run(e.host, "lfs", "fetch", "vm", "vm/main")
	e.run(e.host, "merge", "--ff-only", "vm/main")

	data, err = os.ReadFile(filepath.Join(e.host, "vm.bin"))
	require.NoError(t, err)
	assert.Equal(t, vmContent, data, "the host checkout must contain the object downloaded from the VM")
}
