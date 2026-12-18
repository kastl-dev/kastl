//go:build e2e

package tests

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testRuntimeMount mounts host directories into the running VM with 'kastl mount': read-only
// at /mnt/host/<name>, host changes visible, refusals, the advisory in-use check, the limit,
// unmount, and gone after a restart without leftovers on the host.
func testRuntimeMount(t *testing.T, p *project) {
	refs := filepath.Join(t.TempDir(), "Ref Docs")
	require.NoError(t, os.MkdirAll(refs, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(refs, "a.txt"), []byte("one\n"), 0o644))

	out := p.Kastl("mount", refs)
	assert.Contains(t, out, "read-only at /mnt/host/ref-docs in the VM")
	assert.Equal(t, "one", p.Exec("cat /mnt/host/ref-docs/a.txt"))
	assert.Equal(t, p.Exec("id -un"), p.Exec("stat -c %U /mnt/host/ref-docs/a.txt"), "owned by the login user")
	assert.Contains(t, p.Kastl("status"), "-> /mnt/host/ref-docs (ro, kastl mount: until the VM stops)")
	assert.Contains(t, p.Kastl("mount"), "-> /mnt/host/ref-docs (ro)")

	// Host changes reach the VM; the VM cannot write.
	require.NoError(t, os.WriteFile(filepath.Join(refs, "a.txt"), []byte("two\n"), 0o644))
	assert.Eventually(t, func() bool {
		out, err := p.ExecErr("cat /mnt/host/ref-docs/a.txt")
		return err == nil && out == "two\n"
	}, 10*time.Second, 200*time.Millisecond)
	_, err := p.ExecErr("touch /mnt/host/ref-docs/new")
	assert.Error(t, err)
	assert.NoFileExists(t, filepath.Join(refs, "new"))

	// Refused by the host.
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"mount", p.Dir}, "project folder"},
		{[]string{"mount", filepath.Join(p.Dir, ".git")}, ".git"},
		{[]string{"mount", p.DataDir()}, "kastl's own directory"},
		{[]string{"mount", refs}, "mounted already"},
		{[]string{"mount", "--name", "Bad_Name", refs}, "lowercase letters"},
		{[]string{"unmount", "missing"}, "no such mount"},
	} {
		out, err := p.KastlErr(tt.args...)
		assert.Error(t, err, tt.args)
		assert.Contains(t, out, tt.want, tt.args)
	}

	// In use in the VM (a process has it as working directory): kept unless --force.
	p.Exec("cd /mnt/host/ref-docs && setsid sleep 300 >/dev/null 2>&1 < /dev/null & echo $! > /tmp/busy.pid")
	out, err = p.KastlErr("unmount", "ref-docs")
	require.Error(t, err)
	assert.Contains(t, out, "in use")
	assert.Equal(t, "two", p.Exec("cat /mnt/host/ref-docs/a.txt"))
	out = p.Kastl("unmount", "--force", "/mnt/host/ref-docs")
	assert.Contains(t, out, "Unmounted /mnt/host/ref-docs.")
	_, err = p.ExecErr("test -e /mnt/host/ref-docs/a.txt")
	assert.Error(t, err)
	p.Exec("kill $(cat /tmp/busy.pid)")
	assert.NotContains(t, p.Kastl("status"), "/mnt/host/ref-docs")
	assert.Zero(t, processWith("virtiofsd", refs), "virtiofsd stopped")
	assert.NoFileExists(t, filepath.Join(p.RuntimeDir(), "runtime1.sock.pid"))
	daemonLog, err := os.ReadFile(filepath.Join(p.RuntimeDir(), "daemon.log"))
	require.NoError(t, err)
	assert.NotContains(t, string(daemonLog), "Failed to reset vhost-user", "virtiofsd outlived the device")

	// A share that ends on the host (virtiofsd killed) is taken down by the daemon without
	// the agent; the agent notices the device is gone, so the name is free again.
	p.Kastl("mount", refs)
	pid := processWith("virtiofsd", refs)
	require.NotZero(t, pid)
	require.NoError(t, syscall.Kill(pid, syscall.SIGKILL))
	assert.Eventually(t, func() bool {
		return !strings.Contains(p.Kastl("mount"), "/mnt/host/ref-docs")
	}, 20*time.Second, 200*time.Millisecond, "the daemon drops the ended share")
	// The warning follows the mount list (warnings.json is written at most once a second).
	assert.Eventually(t, func() bool {
		return strings.Contains(p.Kastl("status"), "ended while the VM ran")
	}, 5*time.Second, 200*time.Millisecond, "the daemon warns about the ended share")
	out = p.Kastl("mount", refs)
	assert.Contains(t, out, "Mounted")
	assert.Equal(t, "two", p.Exec("cat /mnt/host/ref-docs/a.txt"))
	p.Kastl("unmount", "ref-docs")

	// At most 8 at a time.
	for i := range 9 {
		dir := filepath.Join(t.TempDir(), fmt.Sprintf("r%d", i))
		require.NoError(t, os.MkdirAll(dir, 0o755))
		out, err := p.KastlErr("mount", dir)
		if i < 8 {
			require.NoError(t, err, out)
			continue
		}
		require.Error(t, err)
		assert.Contains(t, out, "at most 8")
	}
	assert.Equal(t, "r0 r1 r2 r3 r4 r5 r6 r7", p.Exec("ls /mnt/host | tr '\\n' ' ' | sed 's/ $//'"))

	// Gone after a restart, with nothing left on the host.
	p.Kastl("restart")
	assert.Empty(t, p.Exec("ls /mnt/host"))
	assert.Contains(t, p.Kastl("mount"), "No mounts of 'kastl mount'.")
	assert.Zero(t, processWith("virtiofsd", filepath.Join(p.RuntimeDir(), "runtime")))
	matches, err := filepath.Glob(filepath.Join(p.RuntimeDir(), "runtime*"))
	require.NoError(t, err)
	assert.Empty(t, matches)
}
