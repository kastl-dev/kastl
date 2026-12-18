package daemon

import (
	"fmt"
	"io"
	"net"
	"os"
	"runtime/debug"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/logcap"
)

const (
	// consoleRetryInterval is how often the console reader tries to connect to
	// cloud-hypervisor's console socket until it exists, and again after a disconnect.
	// cloud-hypervisor keeps up to 1 MiB of console output meanwhile.
	consoleRetryInterval = 50 * time.Millisecond
	// consoleDrainTimeout bounds how long the daemon waits at its end for the console
	// reader to copy the last output.
	consoleDrainTimeout = 2 * time.Second
	// outputDrainTimeout bounds how long CaptureOutput's stop waits for the last output:
	// a child that outlives the daemon keeps the pipe open.
	outputDrainTimeout = time.Second
)

// readConsole copies the guest serial console from cloud-hypervisor's socket into log until
// cloud-hypervisor exited, and closes consoleDone. Its content comes from the guest, so it
// goes through the size limit of log. It never writes to the socket: that is the input of
// the guest's serial port.
func (d *Daemon) readConsole(log *logcap.Writer) {
	defer close(d.consoleDone)
	for {
		conn, err := net.Dial("unix", d.spec.VM.ConsoleSocket)
		if err == nil {
			// Ends with EOF when cloud-hypervisor exits (or drops the connection).
			_, err = io.Copy(log, conn)
			if err != nil {
				d.logger.Warn("read guest console failed", "err", err)
			}
			_ = conn.Close() // Read-only use.
		}
		select {
		case <-d.chExited:
			return
		case <-time.After(consoleRetryInterval):
		}
	}
}

// waitConsole waits up to timeout for the console reader to end; at once if none runs.
func (d *Daemon) waitConsole(timeout time.Duration) {
	if d.consoleDone == nil {
		return
	}
	select {
	case <-d.consoleDone:
	case <-time.After(timeout):
		d.logger.Warn("console reader did not end, the console log may miss the last output")
	}
}

// CaptureOutput writes the daemon's output to the log file path, limited in size
// (logcap.DefaultLimit): os.Stdout and os.Stderr become a pipe whose content goes to the
// log, handed to every process the daemon starts afterwards (cloud-hypervisor, passt,
// virtiofsd, the egress proxy), some of which log what the guest triggers. The process's
// own descriptors 1 and 2 go to /dev/null instead: the Go runtime writes a fatal error
// there first, with the world (and so the copying goroutine) frozen, and a full pipe would
// block it forever. The runtime writes it to the log file as well (debug.SetCrashOutput).
// The returned stop ends the capture after the last output was written (call it right
// before the process exits; output after it is lost).
//
// If the daemon dies, so does the copying goroutine: its children, which it stops with
// it (Pdeathsig), lose the output they write meanwhile.
func CaptureOutput(path string) (stop func(), err error) {
	log, err := logcap.Open(path, logcap.DefaultLimit)
	if err != nil {
		return nil, err
	}
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		_ = log.Close() // Unused.
		return nil, fmt.Errorf("open %s: %w", os.DevNull, err)
	}
	read, write, err := os.Pipe()
	if err != nil {
		_ = null.Close() // Unused.
		_ = log.Close()  // Unused.
		return nil, fmt.Errorf("create output pipe: %w", err)
	}
	for _, fd := range []int{unix.Stdout, unix.Stderr} {
		err = unix.Dup3(int(null.Fd()), fd, 0)
		if err != nil {
			_ = read.Close()  // Unused.
			_ = write.Close() // Unused.
			_ = null.Close()  // Unused.
			_ = log.Close()   // Unused.
			return nil, fmt.Errorf("redirect output to the log: %w", err)
		}
	}
	// The process's standard output from now on: the daemon's logger and its children
	// write to the pipe. Set once, here at the start of the daemon process.
	os.Stdout, os.Stderr = write, write

	log.OnReopen(func(file *os.File) {
		// Best effort: without it, a fatal error is lost (descriptor 2 is /dev/null).
		_ = debug.SetCrashOutput(file, debug.CrashOptions{})
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(log, read) // Ends when every copy of the write end is closed.
		_ = read.Close()          // Read-only use.
	}()

	return func() {
		// Later output goes nowhere; the pipe ends once the children's copies are closed.
		os.Stdout, os.Stderr = null, null
		_ = write.Close() // The children hold their own copies.
		select {
		case <-done:
		case <-time.After(outputDrainTimeout):
		}
		_ = log.Close() // Later writes are dropped.
	}, nil
}
