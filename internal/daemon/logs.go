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
// (logcap.DefaultLimit): stdout and stderr become a pipe whose content goes to the log,
// inherited by every process the daemon starts afterwards (cloud-hypervisor, passt,
// virtiofsd, the egress proxy), some of which log what the guest triggers. Fatal errors of
// the Go runtime go to the log file directly (debug.SetCrashOutput), as the copying
// goroutine dies with the process. The returned stop ends the capture after the last
// output was written (call it right before the process exits; output after it is lost).
func CaptureOutput(path string) (stop func(), err error) {
	log, err := logcap.Open(path, logcap.DefaultLimit)
	if err != nil {
		return nil, err
	}
	read, write, err := os.Pipe()
	if err != nil {
		_ = log.Close() // Unused.
		return nil, fmt.Errorf("create output pipe: %w", err)
	}
	for _, fd := range []int{unix.Stdout, unix.Stderr} {
		err = unix.Dup3(int(write.Fd()), fd, 0)
		if err != nil {
			_ = read.Close()  // Unused.
			_ = write.Close() // Unused.
			_ = log.Close()   // Unused.
			return nil, fmt.Errorf("redirect output to the log: %w", err)
		}
	}
	_ = write.Close() // stdout and stderr hold the pipe now.

	log.OnReopen(func(file *os.File) {
		// Best effort: the panic would still reach stderr (the pipe), just not the file.
		_ = debug.SetCrashOutput(file, debug.CrashOptions{})
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(log, read) // Ends when every copy of the write end is closed.
		_ = read.Close()          // Read-only use.
	}()

	return func() {
		// Point stdout and stderr away from the pipe: it ends once the children's copies
		// are closed as well.
		null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		if err == nil {
			for _, fd := range []int{unix.Stdout, unix.Stderr} {
				_ = unix.Dup3(int(null.Fd()), fd, 0) // Best effort: then the timeout ends the wait.
			}
			_ = null.Close() // Duplicated.
		}
		select {
		case <-done:
		case <-time.After(outputDrainTimeout):
		}
		_ = log.Close() // Later writes are dropped.
	}, nil
}
