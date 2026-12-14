package agent

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// sshdRestartDelay throttles sshd restarts.
	sshdRestartDelay = time.Second
	// sshdStopTimeout bounds how long sshd may take to exit on stop (see shutdownBudget).
	sshdStopTimeout = 5 * time.Second
	// systemPath is the PATH for processes started by the agent.
	systemPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

// reaper reaps all child processes, as required for PID 1, and delivers
// the exit status of processes started through it.
type reaper struct {
	logger *slog.Logger
	// sigChan receives SIGCHLD. It is registered by newReaper, so no child that exits
	// before run is scheduled goes unnoticed.
	sigChan chan os.Signal

	// mx is held by start from before the fork until the waiter is registered, and by
	// reapAll while it looks up the waiter of a reaped process. A child reaped before its
	// waiter exists therefore blocks reapAll until start registered the waiter.
	mx      sync.Mutex
	waiters map[int]chan unix.WaitStatus
}

// newReaper creates a reaper that is notified of exiting children from now on. Call run
// in a goroutine to start reaping.
func newReaper(logger *slog.Logger) *reaper {
	sigChan := make(chan os.Signal, 16)
	signal.Notify(sigChan, unix.SIGCHLD)
	return &reaper{
		logger:  logger,
		sigChan: sigChan,
		waiters: make(map[int]chan unix.WaitStatus),
	}
}

// run reaps children on every SIGCHLD.
func (r *reaper) run() {
	for range r.sigChan {
		r.reapAll()
	}
}

// reapAll collects all exited children without blocking. Statuses of processes not
// started through start (orphans reparented to PID 1) are discarded: no waiter can ever
// claim them, and keeping them would hand a stale status to a new child that reuses the
// PID.
func (r *reaper) reapAll() {
	for {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || pid <= 0 {
			return
		}

		r.mx.Lock()
		waiter, ok := r.waiters[pid]
		if ok {
			delete(r.waiters, pid)
			waiter <- ws
		}
		r.mx.Unlock()
	}
}

// start starts cmd and returns a channel receiving its exit status.
// cmd must not use non-file stdio, because cmd.Wait is never called.
//
// The lock is held from before the fork: if the child exits and is reaped before its
// waiter is registered, reapAll waits for the lock and then finds the waiter.
func (r *reaper) start(cmd *exec.Cmd) (<-chan unix.WaitStatus, error) {
	r.mx.Lock()
	defer r.mx.Unlock()

	err := cmd.Start()
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", cmd.Path, err)
	}

	waiter := make(chan unix.WaitStatus, 1)
	r.waiters[cmd.Process.Pid] = waiter
	return waiter, nil
}

// supervisor keeps sshd running until stop is called.
type supervisor struct {
	logger   *slog.Logger
	reaper   *reaper
	warnings *warningList
	// cgroup is the session cgroup sshd is started in; nil starts it in the agent's cgroup.
	cgroup *os.File

	mx      sync.Mutex
	ready   bool
	stopped bool
	process *os.Process
	// exited is closed when the current sshd process has been reaped.
	exited chan struct{}
}

// newSupervisor creates a supervisor for sshd. cgroup may be nil.
func newSupervisor(logger *slog.Logger, r *reaper, warnings *warningList, cgroup *os.File) *supervisor {
	return &supervisor{logger: logger, reaper: r, warnings: warnings, cgroup: cgroup}
}

// Ready reports whether sshd is currently running. It is false before the first start
// and while sshd is being restarted after it exited.
func (s *supervisor) Ready() bool {
	s.mx.Lock()
	defer s.mx.Unlock()
	return s.ready
}

// runSSHD starts sshd and restarts it whenever it exits, until stop is called.
func (s *supervisor) runSSHD() {
	for {
		s.mx.Lock()
		if s.stopped {
			s.mx.Unlock()
			return
		}

		cmd := sshdCommand(s.cgroup)
		status, err := s.reaper.start(cmd)
		if err != nil && s.cgroup != nil && maybeCgroupStartError(err) {
			// Try once without the session cgroup: only if sshd starts then was the cgroup the
			// cause, and sshd falls back to the agent's cgroup rather than leaving the VM
			// without sshd. Otherwise (e.g. the binary is missing) the cgroup is kept.
			fallback := sshdCommand(nil)
			fallbackStatus, fallbackErr := s.reaper.start(fallback)
			if fallbackErr == nil {
				s.warnings.add("start sshd in session cgroup: %v", err)
				s.logger.Error("sshd failed to start in session cgroup, started it without", "err", err)
				s.cgroup = nil
				cmd, status, err = fallback, fallbackStatus, nil
			}
		}
		if err != nil {
			s.mx.Unlock()
			s.logger.Error("sshd failed to start", "err", err)
			time.Sleep(sshdRestartDelay)
			continue
		}
		exited := make(chan struct{})
		s.process, s.exited, s.ready = cmd.Process, exited, true
		s.mx.Unlock()

		ws := <-status
		close(exited)

		s.mx.Lock()
		s.ready = false
		stopped := s.stopped
		s.mx.Unlock()
		if stopped {
			return
		}
		s.logger.Warn("sshd exited, restarting", "status", ws.ExitStatus())
		time.Sleep(sshdRestartDelay)
	}
}

// stop terminates sshd, kills it if it has not exited after timeout, and prevents restarts.
func (s *supervisor) stop(timeout time.Duration) {
	s.mx.Lock()
	s.stopped = true
	process, exited := s.process, s.exited
	s.mx.Unlock()

	if process == nil {
		return
	}

	err := process.Signal(unix.SIGTERM)
	if err != nil {
		return // Already exited.
	}

	select {
	case <-exited:
	case <-time.After(timeout):
		_ = process.Kill() // Best effort; powerOff kills everything anyway.
	}
}

// sshdCommand returns the sshd command, started in cgroup (nil: the agent's cgroup).
func sshdCommand(cgroup *os.File) *exec.Cmd {
	cmd := exec.Command(sshdBinary, "-D", "-e", "-f", sshdConfigPath())
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = []string{"PATH=" + systemPath}
	cmd.SysProcAttr = cgroupAttr(cgroup)
	return cmd
}

// maybeCgroupStartError reports whether a start error of a process started with
// CLONE_INTO_CGROUP (cgroupAttr) may have been caused by the cgroup. clone3 then fails with
// EBUSY (no internal processes), EOPNOTSUPP (invalid domain), EACCES/EPERM (no write
// access), EBADF/ENOENT/ENODEV (not a cgroup v2 directory, removed cgroup), EINVAL or ENOSYS
// (no clone3), which os.StartProcess returns wrapped in a *os.PathError. Some of these also
// come from execve (ENOENT, EACCES), so the caller must confirm by starting without the
// cgroup. Lookup errors (*exec.Error) and transient fork errors (EAGAIN, ENOMEM) never are.
func maybeCgroupStartError(err error) bool {
	var execErr *exec.Error
	if errors.As(err, &execErr) {
		return false
	}
	for _, errno := range []unix.Errno{
		unix.EBUSY, unix.EOPNOTSUPP, unix.EACCES, unix.EPERM, unix.EBADF,
		unix.ENOENT, unix.ENODEV, unix.EINVAL, unix.ENOSYS,
	} {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

// cgroupAttr returns process attributes starting a child directly in the given cgroup
// (CLONE_INTO_CGROUP), or nil for the agent's own cgroup.
func cgroupAttr(cgroup *os.File) *syscall.SysProcAttr {
	if cgroup == nil {
		return nil
	}
	return &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgroup.Fd())}
}
