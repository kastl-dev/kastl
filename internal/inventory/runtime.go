package inventory

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"strings"

	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/state"
)

// scanLeftovers inspects the runtime directory of a VM found stopped. The daemon removes
// its PID files on every regular exit (also after a failed start), so one left behind means
// it crashed or was killed. It returns the daemon PID if a daemon started meanwhile,
// otherwise whether the daemon ended without cleaning up and the PID of a cloud-hypervisor
// of this VM that still runs without its daemon (0 if none).
//
// The daemon writes its PID file before anything else and removes it before it exits, so
// the PID files are checked around a second look at the daemon: a daemon that starts or
// exits cleanly during the scan is not reported as crashed.
func scanLeftovers(paths state.Paths) (int, bool, int, error) {
	if !hasPIDFiles(paths) {
		return 0, false, 0, nil
	}
	pid, err := daemon.RunningPID(paths.PIDFile())
	if err != nil || pid != 0 {
		return pid, false, 0, err
	}
	if !hasPIDFiles(paths) {
		return 0, false, 0, nil // Exited cleanly meanwhile.
	}
	return 0, true, StrayVMM(paths), nil
}

// hasPIDFiles reports whether the daemon or VMM PID file exists. Errors other than "not
// found" count as existing.
func hasPIDFiles(paths state.Paths) bool {
	for _, path := range []string{paths.PIDFile(), paths.VMMPIDFile()} {
		_, err := os.Lstat(path)
		if !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

// StrayVMM returns the PID recorded in the VMM PID file if that process is still the
// cloud-hypervisor of this VM, 0 otherwise. The process must pass the API socket of this VM
// (unique per VM), so a reused PID never matches. The process name is not checked: with
// KASTL_CLOUD_HYPERVISOR the binary may have any name.
func StrayVMM(paths state.Paths) int {
	data, err := os.ReadFile(paths.VMMPIDFile())
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0
	}
	cmdline, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil || !usesAPISocket(cmdline, paths.APISocket()) {
		return 0
	}
	return pid
}

// usesAPISocket reports whether a NUL separated cmdline passes the given API socket the
// way the daemon starts cloud-hypervisor (`--api-socket path=<socket>`).
func usesAPISocket(cmdline []byte, socket string) bool {
	want := []byte("path=" + socket)
	args := bytes.Split(cmdline, []byte{0})
	for i := 1; i < len(args); i++ {
		if bytes.Equal(args[i-1], []byte("--api-socket")) && bytes.Equal(args[i], want) {
			return true
		}
	}
	return false
}
