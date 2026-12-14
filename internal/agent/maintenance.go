package agent

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// maintenanceDelay is the time after boot until the first maintenance run, so it does
	// not slow down the start of the VM.
	maintenanceDelay = 10 * time.Minute
	// maintenanceInterval is the time between maintenance runs, like systemd's daily timers.
	maintenanceInterval = 24 * time.Hour
	// varTmpDir is cleaned of old entries, like systemd-tmpfiles-clean does.
	varTmpDir = "/var/tmp"
	// varTmpMaxAge is the age after which entries in varTmpDir are removed (systemd: 30d).
	varTmpMaxAge = 30 * 24 * time.Hour
	// logrotateConf is the logrotate configuration run daily if logrotate is installed.
	logrotateConf = "/etc/logrotate.conf"
	// fitrim is the FITRIM ioctl: _IOWR('X', 121, struct fstrim_range).
	fitrim = 0xC0185879
	// maxCleanErrors caps the cleanup errors logged per run.
	maxCleanErrors = 5
	// maxCleanDepth caps the directory depth below the cleaned directory: every level holds
	// one open descriptor, and users can create arbitrarily deep trees. Deeper subtrees are
	// skipped.
	maxCleanDepth = 64
	// cleanReadChunk is the number of entries read from a directory at once, so huge
	// directories are not loaded into memory as a whole.
	cleanReadChunk = 256
)

// trimTargets are the file systems discarded periodically: the root and data disks.
func trimTargets() []string {
	return []string{"/", "/home"}
}

// runMaintenance runs the periodic jobs systemd timers handle on regular systems
// (fstrim.timer, systemd-tmpfiles-clean.timer, logrotate.timer) after maintenanceDelay
// and then every maintenanceInterval. It never returns.
func runMaintenance(logger *slog.Logger, r *reaper) {
	logger = logger.With("component", "maintenance")
	timer := time.NewTimer(maintenanceDelay)
	for {
		<-timer.C
		maintain(logger, r)
		timer.Reset(maintenanceInterval)
	}
}

// maintain runs all maintenance jobs once. Failures are only logged.
func maintain(logger *slog.Logger, r *reaper) {
	// Discarded blocks are punched out of the sparse disk images on the host.
	for _, target := range trimTargets() {
		trimmed, err := fstrim(target)
		if err != nil {
			logger.Warn("fstrim failed", "target", target, "err", err)
			continue
		}
		logger.Info("fstrim finished", "target", target, "bytes", trimmed)
	}

	removed, errs := cleanOldEntries(varTmpDir, time.Now().Add(-varTmpMaxAge))
	for i, err := range errs {
		if i == maxCleanErrors {
			logger.Warn("more cleanup errors omitted", "dir", varTmpDir, "count", len(errs)-maxCleanErrors)
			break
		}
		logger.Warn("cleanup failed", "dir", varTmpDir, "err", err)
	}
	if removed > 0 {
		logger.Info("removed old entries", "dir", varTmpDir, "count", removed)
	}

	runLogrotate(logger, r)
}

// fstrimRange is struct fstrim_range of the FITRIM ioctl.
type fstrimRange struct {
	start  uint64
	length uint64
	minLen uint64
}

// fstrim discards the unused blocks of the file system mounted at path and returns the
// number of discarded bytes.
func fstrim(path string) (uint64, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() {
		_ = unix.Close(fd) // Read-only directory.
	}()

	trimRange := fstrimRange{length: math.MaxUint64}
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fitrim, uintptr(unsafe.Pointer(&trimRange)))
	if errno != 0 {
		return 0, fmt.Errorf("FITRIM %s: %w", path, errno)
	}
	// The kernel returns the number of discarded bytes in length.
	return trimRange.length, nil
}

// cleanOldEntries removes the entries below dir that were not accessed, modified or changed
// since cutoff, as systemd-tmpfiles --clean does. Directories are removed if they are empty
// afterwards and were not modified since cutoff. dir itself is kept. Symlinks are never
// followed and mount points are not entered. All operations are relative to an opened
// directory, so users cannot redirect the removal by swapping a directory for a symlink.
// Subtrees deeper than maxCleanDepth are skipped (reported as one error).
// It returns the number of removed entries and the errors encountered.
func cleanOldEntries(dir string, cutoff time.Time) (int, []error) {
	return cleanOldEntriesDepth(dir, cutoff, maxCleanDepth)
}

// cleanOldEntriesDepth is cleanOldEntries with the depth limit maxDepth.
func cleanOldEntriesDepth(dir string, cutoff time.Time, maxDepth int) (int, []error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return 0, nil
	}
	if err != nil {
		return 0, []error{fmt.Errorf("open %s: %w", dir, err)}
	}

	var stat unix.Stat_t
	err = unix.Fstat(fd, &stat)
	if err != nil {
		_ = unix.Close(fd) // Read-only directory.
		return 0, []error{fmt.Errorf("stat %s: %w", dir, err)}
	}

	c := &entryCleaner{cutoff: cutoff.Unix(), dev: stat.Dev, maxDepth: maxDepth}
	c.cleanDir(fd, dir, 0)
	return c.removed, c.errs
}

// entryCleaner holds the state of a cleanOldEntries run.
type entryCleaner struct {
	// cutoff is the Unix time entries must be older than.
	cutoff int64
	// kastl is the device of the cleaned directory; other file systems are skipped.
	dev uint64
	// maxDepth is the deepest level cleaned; level 0 is the cleaned directory.
	maxDepth int
	// depthReported is set once a subtree was skipped for its depth.
	depthReported bool
	removed       int
	errs          []error
}

// cleanDir cleans the opened directory fd at the given depth, whose path is only used in
// errors. It closes fd. Entries are read in chunks of cleanReadChunk.
func (c *entryCleaner) cleanDir(fd int, path string, depth int) {
	dir := os.NewFile(uintptr(fd), path)
	defer func() {
		_ = dir.Close() // Read-only directory.
	}()

	for {
		names, err := dir.Readdirnames(cleanReadChunk)
		for _, name := range names {
			c.cleanEntry(fd, path, name, depth)
		}
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			c.errs = append(c.errs, fmt.Errorf("read %s: %w", path, err))
			return
		}
	}
}

// cleanEntry cleans the entry name of the directory fd at the given depth, whose path is
// only used in errors: an old file is removed, a directory is cleaned and then removed if
// it is empty and old.
func (c *entryCleaner) cleanEntry(fd int, path, name string, depth int) {
	entryPath := path + "/" + name
	var stat unix.Stat_t
	err := unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if err != nil {
		if !errors.Is(err, unix.ENOENT) {
			c.errs = append(c.errs, fmt.Errorf("stat %s: %w", entryPath, err))
		}
		return
	}
	if stat.Dev != c.dev {
		return // Mount point.
	}

	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		if c.isOld(stat.Atim, stat.Mtim, stat.Ctim) {
			c.unlink(fd, name, entryPath, 0)
		}
		return
	}

	if depth+1 > c.maxDepth {
		if !c.depthReported {
			c.depthReported = true
			c.errs = append(c.errs, fmt.Errorf("skip %s and other subtrees deeper than %d levels", entryPath, c.maxDepth))
		}
		return
	}
	sub, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		c.errs = append(c.errs, fmt.Errorf("open %s: %w", entryPath, err))
		return
	}
	c.cleanDir(sub, entryPath, depth+1)

	// The modification time from before cleaning counts: removing entries updates it.
	// The access time is ignored, reading the directory above updates it.
	if c.isOld(stat.Mtim) {
		c.unlink(fd, name, entryPath, unix.AT_REMOVEDIR)
	}
}

// isOld reports whether all times are before the cutoff.
func (c *entryCleaner) isOld(times ...unix.Timespec) bool {
	for _, t := range times {
		if t.Sec >= c.cutoff {
			return false
		}
	}
	return true
}

// unlink removes name from the directory fd. A directory that is not empty is kept silently.
func (c *entryCleaner) unlink(fd int, name, path string, flags int) {
	err := unix.Unlinkat(fd, name, flags)
	if errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOENT) {
		return
	}
	if err != nil {
		c.errs = append(c.errs, fmt.Errorf("remove %s: %w", path, err))
		return
	}
	c.removed++
}

// runLogrotate runs logrotate with the system configuration, if both are installed.
func runLogrotate(logger *slog.Logger, r *reaper) {
	logrotate := lookPath("logrotate", systemPath)
	if logrotate == "" {
		return
	}
	_, err := os.Stat(logrotateConf)
	if err != nil {
		return
	}

	cmd := exec.Command(logrotate, logrotateConf)
	cmd.Env = []string{"PATH=" + systemPath, "HOME=/root", "USER=root", "LOGNAME=root"}
	cmd.Dir = "/"
	runLogged(logger, r, cmd, "root")
}
