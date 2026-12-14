package agent

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/seed"
)

const (
	// nofileSoft and nofileHard are the RLIMIT_NOFILE values for all guest processes,
	// matching systemd's defaults (DefaultLimitNOFILE=1024:524288).
	nofileSoft = 1024
	nofileHard = 524288
)

// reexecWithFileLimit gives the agent a high open file limit while its children keep the
// usual soft limit of 1024 (select() and old programs break above it).
//
// The Go runtime raises its own soft limit to the hard limit at startup and restores the
// original soft limit in every child it starts, unless syscall.Setrlimit is called later.
// The kernel starts PID 1 with 1024:4096, so the agent sets 1024:524288 and executes
// itself again: the new runtime raises the agent to 524288 (each SSH session and forwarded
// connection costs it two descriptors) and starts children with 1024:524288. It returns
// only if the limit is already set or the re-exec failed (then the agent and its children
// share 1024:524288, see setBootLimits).
func reexecWithFileLimit() error {
	var lim unix.Rlimit
	err := unix.Getrlimit(unix.RLIMIT_NOFILE, &lim)
	if err != nil {
		return fmt.Errorf("get open file limit: %w", err)
	}
	if lim.Max == nofileHard {
		return nil // Executed again already.
	}
	err = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: nofileSoft, Max: nofileHard})
	if err != nil {
		return fmt.Errorf("set open file limit: %w", err)
	}
	err = syscall.Exec(seed.AgentPath, os.Args, os.Environ())
	return fmt.Errorf("execute %s with the new open file limit: %w", seed.AgentPath, err)
}

// setBootLimits does what systemd sets up for every process on regular systems: it disables
// the immediate reboot on ctrl-alt-del and checks the open file limit inherited by all
// children (see reexecWithFileLimit). Failures are returned as warnings.
func setBootLimits(reexecErr error) []string {
	var warnings []string

	// With CAD off the kernel sends SIGINT to PID 1, which the agent drops, instead of
	// rebooting immediately without syncing.
	err := unix.Reboot(unix.LINUX_REBOOT_CMD_CAD_OFF)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("disable ctrl-alt-del: %v", err))
	}

	if reexecErr != nil {
		warnings = append(warnings, fmt.Sprintf("open file limit: %v", reexecErr))
	}
	return warnings
}
