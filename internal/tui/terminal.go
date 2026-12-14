package tui

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// ignoreStopScript runs its arguments with SIGTSTP ignored (inherited through exec).
	ignoreStopScript = `trap '' TSTP; exec "$@"`
	// terminalOutputDelay is how long Run waits for the output pipe to close after the
	// command ended (exec.Cmd.WaitDelay): a helper it left running (an ssh master, a
	// credential daemon) may hold it open, and the UI would stay suspended for good.
	terminalOutputDelay = 5 * time.Second
)

// terminalCommand runs a command on the terminal of the suspended UI (tea.ExecCommand),
// so it can prompt there, and keeps a copy of its output (at most maxOutputBytes) for [3].
//
// If the UI's input is its controlling terminal, the command runs in a process group of
// its own in the terminal's foreground, like a shell runs a job: Ctrl-C and Ctrl-\ reach
// only the command and what it started, never the UI and the git processes it runs
// meanwhile (a merge of another project, scans). The command ignores Ctrl-Z: a stopped
// foreground group would leave the terminal to nobody (the UI only waits for its exit).
// Afterwards the UI takes the foreground back.
type terminalCommand struct {
	cmd *exec.Cmd
	// title is printed before the command runs (the screen is empty otherwise).
	title  string
	stdout io.Writer
	// tty is the UI's input if it is a file (the terminal).
	tty *os.File
	// outputDelay overrides terminalOutputDelay (tests).
	outputDelay time.Duration
	out         boundedBuffer
	// ran is set once Run ended, err is its result (tea.Exec passes on the error of
	// restoring the terminal instead).
	ran bool
	err error
}

// SetStdin implements tea.ExecCommand. Prompts read /dev/tty; stdin is only passed on as
// a file, a reader would need a copying goroutine that steals input after the command.
func (c *terminalCommand) SetStdin(r io.Reader) {
	f, ok := r.(*os.File)
	if ok {
		c.cmd.Stdin = f
		c.tty = f
	}
}

// SetStdout implements tea.ExecCommand.
func (c *terminalCommand) SetStdout(w io.Writer) {
	c.stdout = w
}

// SetStderr implements tea.ExecCommand. The command's stderr goes to the terminal's
// stdout too (see Run).
func (*terminalCommand) SetStderr(io.Writer) {}

// Run implements tea.ExecCommand.
func (c *terminalCommand) Run() error {
	c.err = c.run()
	c.ran = true
	return c.err
}

// run runs the command, see terminalCommand.
func (c *terminalCommand) run() error {
	name := c.cmd.Args[0]
	if c.cmd.Err != nil {
		return fmt.Errorf("%s: %w", name, c.cmd.Err)
	}
	var out io.Writer = &c.out
	if c.stdout != nil {
		_, _ = fmt.Fprintln(c.stdout, c.title) // Only informative; the command's result counts.
		out = io.MultiWriter(c.stdout, &c.out)
	}
	cmd := c.cmd
	fd, foreground := foregroundTerminal(c.tty)
	if foreground {
		// The arguments follow the script as "$@" ($0 is "sh"), never as part of it.
		cmd = exec.Command("/bin/sh", append([]string{"-c", ignoreStopScript, "sh", c.cmd.Path}, c.cmd.Args[1:]...)...)
		cmd.Dir, cmd.Env, cmd.Stdin = c.cmd.Dir, c.cmd.Env, c.cmd.Stdin
		cmd.SysProcAttr = &syscall.SysProcAttr{Foreground: true, Ctty: fd}
	}
	// One writer for both: exec.Cmd then uses one pipe and one copying goroutine, so the
	// writers are never used concurrently and the output keeps its order.
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = terminalOutputDelay
	if c.outputDelay > 0 {
		cmd.WaitDelay = c.outputDelay
	}
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The command itself succeeded; only a helper it left behind held the output.
		err = nil
	}
	if foreground {
		// Also after a failed start: the child may have taken the foreground before exec.
		restoreErr := takeForeground(fd)
		if restoreErr != nil {
			err = errors.Join(err, restoreErr)
		}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// foregroundTerminal returns the descriptor of tty if it is the controlling terminal of
// this process and this process group is in its foreground.
func foregroundTerminal(tty *os.File) (int, bool) {
	if tty == nil {
		return 0, false
	}
	// SyscallConn, not Fd: Fd would switch the terminal to blocking mode.
	conn, err := tty.SyscallConn()
	if err != nil {
		return 0, false
	}
	var fd int
	var pgrp int
	var pgrpErr error
	err = conn.Control(func(raw uintptr) {
		fd = int(raw)
		// Fails unless tty is the controlling terminal.
		pgrp, pgrpErr = unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	})
	if err != nil || pgrpErr != nil || pgrp != unix.Getpgrp() {
		return 0, false
	}
	return fd, true
}

// takeForeground puts the process group of the UI back in the foreground of the terminal
// fd. A background process group may only do that with SIGTTOU blocked or ignored
// (otherwise the kernel stops it); the signal is blocked on this thread only, as
// ignoring it would be inherited by every command started later.
func takeForeground(fd int) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var block, old unix.Sigset_t
	sig := uint(unix.SIGTTOU) - 1
	block.Val[sig/64] |= 1 << (sig % 64)
	err := unix.PthreadSigmask(unix.SIG_BLOCK, &block, &old)
	if err != nil {
		return fmt.Errorf("block SIGTTOU: %w", err)
	}
	err = unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, unix.Getpgrp())
	// Restoring the mask of this thread cannot fail with a valid how.
	_ = unix.PthreadSigmask(unix.SIG_SETMASK, &old, nil)
	if err != nil {
		return fmt.Errorf("take back the terminal: %w", err)
	}
	return nil
}

// lines returns the kept output as lines (see readLines).
func (c *terminalCommand) lines() []string {
	var lines []string
	// Reading from memory cannot fail.
	_ = readLines(bytes.NewReader(c.out.buf.Bytes()), maxJobLineBytes, func(line string) { lines = append(lines, line) })
	if c.out.truncated {
		lines = append(lines, "(further output not shown)")
	}
	return lines
}

// boundedBuffer keeps the first maxOutputBytes written to it and drops the rest.
type boundedBuffer struct {
	buf       bytes.Buffer
	truncated bool
}

// Write implements io.Writer; it never fails, so the writer it is teed with gets all.
func (b *boundedBuffer) Write(p []byte) (int, error) {
	kept := p
	room := maxOutputBytes - b.buf.Len()
	if len(kept) > room {
		b.truncated = true
		kept = kept[:max(room, 0)]
	}
	_, _ = b.buf.Write(kept) // bytes.Buffer.Write never fails.
	return len(p), nil
}
