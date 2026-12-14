package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ErrLocked is returned by TryLock if another process holds the lock.
var ErrLocked = errors.New("locked by another process")

// Lock is an exclusive advisory file lock (flock). The kernel releases it when the
// process exits, so a crashed holder never leaves a stale lock behind.
type Lock struct {
	file *os.File
}

// TryLock acquires the exclusive lock on path without blocking. The file and its parent
// directory are created if missing. It returns ErrLocked if another process holds the lock.
func TryLock(path string) (*Lock, error) {
	return acquire(path, syscall.LOCK_EX|syscall.LOCK_NB)
}

// AcquireLock acquires the exclusive lock on path, blocking until it is available.
func AcquireLock(path string) (*Lock, error) {
	return acquire(path, syscall.LOCK_EX)
}

// acquire opens path and applies flock with the given operation.
func acquire(path string, how int) (*Lock, error) {
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return nil, fmt.Errorf("create lock directory for %s: %w", path, err)
	}

	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}

	for {
		err = syscall.Flock(int(file.Fd()), how)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		_ = file.Close() // The lock error takes precedence.
		return nil, ErrLocked
	}
	if err != nil {
		_ = file.Close() // The lock error takes precedence.
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return &Lock{file: file}, nil
}

// Release releases the lock. The lock file is kept, removing it would race with
// processes that opened it but did not lock it yet.
func (l *Lock) Release() error {
	err := l.file.Close() // Closing the descriptor releases the flock.
	if err != nil {
		return fmt.Errorf("release lock %s: %w", l.file.Name(), err)
	}
	return nil
}

// DaemonLock returns the lock file held by the daemon for its whole lifetime.
func (p Paths) DaemonLock() string { return filepath.Join(p.Runtime, "daemon.lock") }

// CLILock returns the lock file serializing state-changing kastl commands (up, build, destroy) on the VM.
func (p Paths) CLILock() string { return filepath.Join(p.Data, ".cli.lock") }

// LockVM acquires the CLI lock of the VM. It fails if another kastl command operates on the VM.
func (p Paths) LockVM() (*Lock, error) {
	lock, err := TryLock(p.CLILock())
	if errors.Is(err, ErrLocked) {
		return nil, fmt.Errorf("another kastl command is operating on VM %q, try again later", filepath.Base(p.Data))
	}
	return lock, err
}

// lockPath returns the roots-level lock serializing VM ID and SSH port allocation.
func (r Roots) lockPath() string { return filepath.Join(r.Data, ".alloc.lock") }

// lock acquires the roots-level allocation lock, blocking briefly held by other kastl processes.
func (r Roots) lock() (*Lock, error) {
	return AcquireLock(r.lockPath())
}

// LockAllocation acquires the roots-level lock that ClaimID and AllocatePort hold. Removing
// a VM under it keeps a concurrent ClaimID from binding the VM while it is deleted.
func (r Roots) LockAllocation() (*Lock, error) {
	return r.lock()
}
