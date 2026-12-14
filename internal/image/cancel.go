package image

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// Timeouts of runCmdGroup, see groupStopTimeouts.
const (
	cancelStepTimeout  = 10 * time.Second
	cancelGroupTimeout = 5 * time.Second
	outputCloseTimeout = 5 * time.Second
)

// isBuildahRuntime reports whether argv0 is a name under which podman re-executes itself
// to run a RUN step of a build. The step's processes run below it in a session of their own.
func isBuildahRuntime(argv0 string) bool {
	return argv0 == "buildah-oci-runtime" || argv0 == "buildah-chroot-runtime"
}

// groupStopTimeouts are the escalation steps when a command started by runGroup is
// cancelled.
type groupStopTimeouts struct {
	// Step is how long a cancelled build may take to fail its current RUN step and clean up
	// after its runtime got SIGTERM, before the whole group gets SIGTERM.
	Step time.Duration
	// Group is how long the group may take to end after SIGTERM, before it gets SIGKILL.
	Group time.Duration
	// Output is how long Wait waits for the output pipe to close after the command ended
	// (exec.Cmd.WaitDelay). Unless w is a file, the command writes into a pipe, which
	// processes outside the group (a RUN step in its own session) may hold open, even after
	// SIGKILL to the group; Wait would never return.
	Output time.Duration
}

// runCmdGroup runs a command with its output streamed to w, in a process group of its own:
// its descendants must end with it ('podman unshare' does not pass signals on). Cancelling
// ctx stops the group in steps (see stopGroup) and returns the context error.
func runCmdGroup(ctx context.Context, w io.Writer, name string, args ...string) error {
	timeouts := groupStopTimeouts{Step: cancelStepTimeout, Group: cancelGroupTimeout, Output: outputCloseTimeout}
	return runGroup(ctx, timeouts, w, name, args...)
}

// runGroup implements runCmdGroup with the given timeouts.
func runGroup(ctx context.Context, timeouts groupStopTimeouts, w io.Writer, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = w
	cmd.Stderr = w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = timeouts.Output
	err := cmd.Start()
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	select {
	case err = <-done:
		return err
	case <-ctx.Done():
	}
	stopGroup(cmd.Process.Pid, timeouts, done)
	return ctx.Err()
}

// stopGroup ends the process group pgid and returns once its leader ended (done).
//
// A RUN step runs in a session of its own (crun), outside the group: killing podman would
// leave it running, and podman ends on a signal without removing its build container
// (also with --force-rm). So the RUN step's runtime gets SIGTERM first: it kills the
// step's processes, the step fails, and podman removes the container and exits on its own.
// Without a RUN step (pull, COPY, commit), or if podman does not end in time, the whole
// group gets SIGTERM (the runtime then kills the step as well, the container stays), and
// SIGKILL as the last resort.
//
// Once done delivered, the leader is reaped, and the ID of an empty group could be reused:
// stopGroup returns as soon as it sees done, and checks it before the first signal, as the
// command may have ended together with the cancellation.
func stopGroup(pgid int, timeouts groupStopTimeouts, done <-chan error) {
	select {
	case <-done:
		return
	default:
	}
	runtimes := groupProcesses(pgid, isBuildahRuntime)
	for _, pid := range runtimes {
		_ = syscall.Kill(pid, syscall.SIGTERM) // It may have ended meanwhile.
	}
	if len(runtimes) > 0 && waitDone(done, timeouts.Step) {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM) // The group may have ended meanwhile.
	if waitDone(done, timeouts.Group) {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL) // The group may have ended meanwhile.
	<-done
}

// waitDone reports whether done delivers within timeout.
func waitDone(done <-chan error, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// groupProcesses returns the processes of process group pgid whose argv[0] matches.
// Processes that end while it reads /proc are skipped.
func groupProcesses(pgid int, matches func(argv0 string) bool) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil // Without /proc the group is stopped by signal alone.
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		group, err := parseStatGroup(stat)
		if err != nil || group != pgid {
			continue
		}
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			continue
		}
		argv0, _, _ := bytes.Cut(cmdline, []byte{0})
		if matches(string(argv0)) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// parseStatGroup returns the process group ID from the content of /proc/<pid>/stat. The
// command name in parentheses may contain spaces and parentheses, so the fields are
// counted after the last ')': state, ppid, pgrp.
func parseStatGroup(stat []byte) (int, error) {
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, errors.New("no command name in process stat")
	}
	fields := bytes.Fields(stat[end+1:])
	if len(fields) < 3 {
		return 0, errors.New("process stat too short")
	}
	pgid, err := strconv.Atoi(string(fields[2]))
	if err != nil {
		return 0, fmt.Errorf("process group in stat: %w", err)
	}
	return pgid, nil
}
