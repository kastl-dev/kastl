package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/vmnet"
)

// TestStartPasta starts a process in the namespaces of the passt sandbox (sandboxAttr) and
// real pasta for it: pasta must join them by PID, write its PID file only after it
// configured the namespace, and keep running until it is stopped.
func TestStartPasta(t *testing.T) {
	_, err := exec.LookPath("pasta")
	if err != nil {
		t.Skip("pasta not found")
	}
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = sandboxAttr()
	sandbox, err := startHelper(cmd)
	if err != nil {
		t.Skipf("unprivileged user and network namespaces are not available: %v", err)
	}
	defer sandbox.stop(time.Second)

	pidFile := filepath.Join(t.TempDir(), "pasta.pid")
	require.NoError(t, os.WriteFile(pidFile, []byte("stale"), 0o600))
	d := &Daemon{spec: Spec{PastaPIDFile: pidFile}}
	pasta, err := d.startPasta(sandbox.cmd.Process.Pid)
	require.NoError(t, err)
	defer pasta.stop(time.Second)

	pid, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprint(pasta.cmd.Process.Pid), strings.TrimSpace(string(pid)))
	// The default route via the namespace gateway 169.254.2.1 (little endian hex) exists.
	routes, err := os.ReadFile(fmt.Sprintf("/proc/%d/net/route", sandbox.cmd.Process.Pid))
	require.NoError(t, err)
	assert.Regexp(t, `(?m)^\S+\t00000000\t0102FEA9\t`, string(routes))

	// pasta does not watch the namespace (--no-netns-quit, see vmnet.PastaCommand): the
	// daemon stops it.
	sandbox.stop(time.Second)
	select {
	case <-pasta.exited:
		t.Fatalf("pasta ended with the namespace: %v", pasta.err)
	case <-time.After(1500 * time.Millisecond): // pasta's fallback check runs every second.
	}
	pasta.stop(5 * time.Second)
	select {
	case <-pasta.exited:
	default:
		t.Fatal("pasta not reaped after stop")
	}
}

func TestStartPastaFails(t *testing.T) {
	_, err := exec.LookPath("pasta")
	if err != nil {
		t.Skip("pasta not found")
	}
	// No such process: pasta ends before writing its PID file.
	d := &Daemon{spec: Spec{PastaPIDFile: filepath.Join(t.TempDir(), "pasta.pid")}}
	_, err = d.startPasta(1 << 30)
	require.ErrorContains(t, err, "pasta: ended before creating")
}

func TestStartPasstWithoutPIDFile(t *testing.T) {
	d := &Daemon{}
	_, _, _, err := d.startPasst(vmnet.PasstCommand(d.spec.VM.PasstSocket), d.spec.VM.PasstSocket, "passt")
	require.ErrorContains(t, err, "no PID file for pasta")
}

func TestStartPasstWithoutNetfilterSocket(t *testing.T) {
	d := &Daemon{spec: Spec{PastaPIDFile: filepath.Join(t.TempDir(), "pasta.pid")}}
	_, _, _, err := d.startPasst(vmnet.PasstCommand(d.spec.VM.PasstSocket), d.spec.VM.PasstSocket, "passt")
	require.ErrorContains(t, err, "no netfilter control socket")
}

// TestSandboxAttr checks the credentials of the passt sandbox: the host user keeps its ID in
// the new user namespace (passt must not be root there, see sandboxAttr) and has exactly
// CAP_NET_ADMIN.
func TestSandboxAttr(t *testing.T) {
	cmd := exec.Command("cat", "/proc/self/status")
	cmd.SysProcAttr = sandboxAttr()
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("unprivileged user and network namespaces are not available: %v", err)
	}
	status := string(out)
	uid := os.Getuid()
	assert.Regexp(t, fmt.Sprintf(`(?m)^Uid:\t%d\t%d\t%d\t%d$`, uid, uid, uid, uid), status)
	netAdmin := fmt.Sprintf("%016x", uint64(1)<<unix.CAP_NET_ADMIN)
	assert.Regexp(t, `(?m)^CapEff:\t`+netAdmin+`$`, status)
	assert.Regexp(t, `(?m)^CapAmb:\t`+netAdmin+`$`, status)
}
