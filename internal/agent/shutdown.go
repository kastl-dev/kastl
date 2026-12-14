package agent

import (
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
)

const (
	// inputDir holds the evdev devices; the ACPI power button is one of them.
	inputDir = "/dev/input"
	// inputEventSize is the size of struct input_event on 64-bit Linux: a 16 byte timeval,
	// type (u16), code (u16) and value (s32).
	inputEventSize = 24
	// evKey is the input event type of key presses (EV_KEY).
	evKey = 0x01
	// keyPower is the key code of the power button (KEY_POWER).
	keyPower = 116
)

// shutdownRequest collects shutdown requests from several sources (control API, power
// button). Only the first request has an effect.
type shutdownRequest struct {
	once sync.Once
	done chan struct{}
}

// newShutdownRequest creates a pending shutdown request.
func newShutdownRequest() *shutdownRequest {
	return &shutdownRequest{done: make(chan struct{})}
}

// Request requests the shutdown. It is safe to call multiple times and concurrently.
func (s *shutdownRequest) Request() {
	s.once.Do(func() {
		close(s.done)
	})
}

// Done returns a channel closed once the shutdown has been requested.
func (s *shutdownRequest) Done() <-chan struct{} {
	return s.done
}

// watchPowerButton requests a shutdown when the ACPI power button is pressed, as logind does
// on regular systems. The daemon presses it (cloud-hypervisor vm.power-button) if the
// control API is unreachable. Every evdev device is watched; the guest kernel has no
// keyboard drivers, so these are only the ACPI buttons.
func watchPowerButton(logger *slog.Logger, dir string, request func()) error {
	paths, err := filepath.Glob(filepath.Join(dir, "event*"))
	if err != nil {
		return fmt.Errorf("list input devices: %w", err)
	}
	if len(paths) == 0 {
		return fmt.Errorf("no input devices in %s", dir)
	}

	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open input device: %w", err)
		}
		go func() {
			defer func() {
				_ = f.Close() // Read-only device.
			}()
			err := readPowerButton(f, request)
			logger.Warn("power button watcher stopped", "device", path, "err", err)
		}()
	}
	return nil
}

// readPowerButton reads input events from r and calls request on every power key press.
// It only returns when reading fails.
func readPowerButton(r io.Reader, request func()) error {
	event := make([]byte, inputEventSize)
	for {
		_, err := io.ReadFull(r, event)
		if err != nil {
			return fmt.Errorf("read input event: %w", err)
		}
		if isPowerKeyPress(event) {
			request()
		}
	}
}

// isPowerKeyPress reports whether the raw input event is a press of the power key.
func isPowerKeyPress(event []byte) bool {
	var (
		eventType = binary.NativeEndian.Uint16(event[16:18])
		code      = binary.NativeEndian.Uint16(event[18:20])
		value     = int32(binary.NativeEndian.Uint32(event[20:24]))
	)
	return eventType == evKey && code == keyPower && value == 1
}
