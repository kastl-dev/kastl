package agent

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/seed"
)

const (
	// dataMountTemp is where the data disk is mounted during initialization.
	dataMountTemp = "/run/kastl/data"
	// dataInitMarker marks a data disk whose /home content has been initialized.
	dataInitMarker = ".kastl-initialized"
	// dataInitTemp is the directory on the data disk the image /home is copied into
	// before its entries are moved into place. It makes the initialization restartable.
	dataInitTemp = ".kastl-init.tmp"
	// dataInitComplete marks a complete copy inside dataInitTemp.
	dataInitComplete = ".complete"
)

// mount describes a filesystem mounted during early boot.
type mount struct {
	source string
	target string
	fstype string
	flags  uintptr
	data   string
	mode   os.FileMode
}

// earlyMounts returns the pseudo filesystems e2fsck needs to check the read-only root disk:
// /proc (mount status), /sys (disk serials) and /dev (the device node). Their mount points
// exist in every image, so nothing has to be created on the read-only root.
func earlyMounts() []mount {
	return []mount{
		{source: "proc", target: "/proc", fstype: "proc", flags: unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, mode: 0o555},
		{source: "sysfs", target: "/sys", fstype: "sysfs", flags: unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, mode: 0o555},
		{source: "devtmpfs", target: "/dev", fstype: "devtmpfs", flags: unix.MS_NOSUID, data: "mode=0755", mode: 0o755},
	}
}

// baseMounts returns the remaining pseudo filesystems required by a minimal Linux userspace.
// They are mounted once the root disk is writable, as missing mount points are created.
func baseMounts() []mount {
	return []mount{
		{source: "devpts", target: "/dev/pts", fstype: "devpts", flags: unix.MS_NOSUID | unix.MS_NOEXEC, data: "newinstance,ptmxmode=0666,mode=0620,gid=5", mode: 0o755},
		{source: "tmpfs", target: "/dev/shm", fstype: "tmpfs", flags: unix.MS_NOSUID | unix.MS_NODEV, data: "mode=1777", mode: 0o1777},
		// POSIX message queues (mq_open), mounted by systemd's kastl-mqueue.mount on regular systems.
		{source: "mqueue", target: "/dev/mqueue", fstype: "mqueue", flags: unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, mode: 0o755},
		{source: "tmpfs", target: "/run", fstype: "tmpfs", flags: unix.MS_NOSUID | unix.MS_NODEV, data: "mode=0755", mode: 0o755},
		{source: "tmpfs", target: "/tmp", fstype: "tmpfs", flags: unix.MS_NOSUID | unix.MS_NODEV, data: "mode=1777", mode: 0o1777},
		{source: "cgroup2", target: "/sys/fs/cgroup", fstype: "cgroup2", flags: unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, mode: 0o555},
	}
}

// mountAll mounts the given filesystems. Already mounted targets (e.g. /dev with
// CONFIG_DEVTMPFS_MOUNT) are left as they are.
func mountAll(mounts []mount) error {
	for _, m := range mounts {
		err := os.MkdirAll(m.target, m.mode)
		if err != nil {
			return fmt.Errorf("create %s: %w", m.target, err)
		}

		err = unix.Mount(m.source, m.target, m.fstype, m.flags, m.data)
		if err != nil && !errors.Is(err, unix.EBUSY) {
			return fmt.Errorf("mount %s on %s: %w", m.fstype, m.target, err)
		}
	}
	return nil
}

// mountEarly mounts the pseudo filesystems needed before the root disk is writable.
func mountEarly() error {
	return mountAll(earlyMounts())
}

// mountBase mounts the remaining pseudo filesystems and creates the standard /dev links.
func mountBase() error {
	err := mountAll(baseMounts())
	if err != nil {
		return err
	}

	// Use the ptmx of the private devpts instance.
	err = os.Remove("/dev/ptmx")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove /dev/ptmx: %w", err)
	}
	err = os.Symlink("pts/ptmx", "/dev/ptmx")
	if err != nil {
		return fmt.Errorf("link /dev/ptmx: %w", err)
	}

	links := map[string]string{
		"/dev/fd":     "/proc/self/fd",
		"/dev/stdin":  "/proc/self/fd/0",
		"/dev/stdout": "/proc/self/fd/1",
		"/dev/stderr": "/proc/self/fd/2",
	}
	for link, target := range links {
		err = os.Symlink(target, link)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("link %s: %w", link, err)
		}
	}

	return nil
}

// setDeviceModes makes /dev/net/tun, /dev/fuse and /dev/kvm world read-writable, as udev
// does on regular systems (devtmpfs creates them root-only). Rootless podman needs the
// first two: pasta opens /dev/net/tun, fuse-overlayfs and FUSE mounts open /dev/fuse.
// /dev/kvm only exists with vm.nested and lets the login user run VMs inside the VM.
func setDeviceModes() error {
	for _, dev := range []string{"/dev/net/tun", "/dev/fuse", "/dev/kvm"} {
		err := os.Chmod(dev, 0o666)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("chmod %s: %w", dev, err)
		}
	}
	return nil
}

// findDiskBySerial returns the /dev path of the virtio-blk disk with the given serial.
func findDiskBySerial(serial string) (string, error) {
	entries, err := os.ReadDir("/sys/block")
	if err != nil {
		return "", fmt.Errorf("list block devices: %w", err)
	}

	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join("/sys/block", e.Name(), "serial"))
		if err != nil {
			continue // Not every block device exposes a serial.
		}
		if normalizeSerial(data) == serial {
			return "/dev/" + e.Name(), nil
		}
	}
	return "", fmt.Errorf("no disk with serial %q found", serial)
}

// normalizeSerial strips the newline and padding from a sysfs virtio-blk serial.
// The kernel reports all 20 ID bytes, and cloud-hypervisor pads serials with NUL bytes.
func normalizeSerial(data []byte) string {
	return strings.Trim(string(data), " \t\n\x00")
}

// setupData checks and mounts the persistent data disk on /home. On first use the /home
// content of the image is copied onto the disk. Filesystem check problems are returned as
// warnings.
func setupData(logger *slog.Logger, r *reaper) ([]string, error) {
	dev, err := findDiskBySerial(seed.DataSerial)
	if err != nil {
		return nil, err
	}

	warnings := checkFilesystem(logger, r, dev)

	err = os.MkdirAll(dataMountTemp, 0o755)
	if err != nil {
		return warnings, fmt.Errorf("create %s: %w", dataMountTemp, err)
	}

	err = unix.Mount(dev, dataMountTemp, "ext4", unix.MS_NOATIME, "")
	if err != nil {
		return warnings, fmt.Errorf("mount %s: %w", dev, err)
	}

	// Grow the filesystem if the host enlarged the disk, but never one with errors left.
	if len(warnings) == 0 {
		warnings = append(warnings, growData(logger, dev)...)
	} else {
		logger.Warn("not growing the data disk filesystem after a failed filesystem check", "device", dev)
	}

	marker := filepath.Join(dataMountTemp, dataInitMarker)
	// Lstat and O_NOFOLLOW throughout: the top of the data disk is /home, where the login
	// user may have replaced these names by symlinks (root would follow them otherwise).
	info, err := os.Lstat(marker)
	if errors.Is(err, os.ErrNotExist) {
		logger.Info("initializing data disk from image /home")
		err = initDataDisk("/home", dataMountTemp)
		if err != nil {
			return warnings, fmt.Errorf("initialize data disk: %w", err)
		}
	} else if err != nil {
		return warnings, fmt.Errorf("stat %s: %w", marker, err)
	} else {
		if !info.Mode().IsRegular() {
			// Replaced by the user (a symlink): the disk was initialized before (only then
			// can the user write there); restore a real marker.
			err = writeMarker(marker)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("restore data disk marker: %v", err))
			}
		}
		// Initialized, but the cleanup of the copy was interrupted (power loss after the
		// marker was written): the partial copy would stay on the disk forever. RemoveAll
		// removes a symlink itself, not its target.
		err = os.RemoveAll(filepath.Join(dataMountTemp, dataInitTemp))
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("remove leftover of the data disk initialization: %v", err))
		}
	}

	err = os.MkdirAll("/home", 0o755)
	if err != nil {
		return warnings, fmt.Errorf("create /home: %w", err)
	}
	err = unix.Mount(dataMountTemp, "/home", "", unix.MS_MOVE, "")
	if err != nil {
		return warnings, fmt.Errorf("move data disk to /home: %w", err)
	}
	return warnings, nil
}

// growData extends the data disk filesystem mounted at dataMountTemp to the size of kastl.
// A failure is a warning: /home stays usable at its previous size.
func growData(logger *slog.Logger, dev string) []string {
	before, after, err := growFilesystem(dataMountTemp, dev)
	if err != nil {
		return []string{fmt.Sprintf("grow the data disk filesystem: %v", err)}
	}
	if after > before {
		logger.Info("grew the data disk filesystem", "device", dev, "from", before, "to", after)
	}
	return nil
}

// e2fsck exit code bits, see e2fsck(8).
const (
	fsckCorrected   = 1
	fsckReboot      = 2
	fsckUncorrected = 4
	fsckOperational = 8
	fsckUsage       = 16
	fsckCancelled   = 32
	fsckLibrary     = 128
	// fsckFailed are the bits meaning that e2fsck failed rather than found errors.
	fsckFailed = fsckOperational | fsckUsage | fsckCancelled | fsckLibrary
)

// runE2fsck runs kastl's static e2fsck with -p on kastl, which must be unmounted or the read-only
// root, and returns its exit code.
func runE2fsck(r *reaper, dev string) (int, error) {
	cmd := exec.Command(seed.E2fsckPath, "-p", dev)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stdout
	cmd.Env = []string{"PATH=" + systemPath}

	status, err := r.start(cmd)
	if err != nil {
		return 0, err
	}
	ws := <-status
	if ws.Signaled() {
		return 0, e2fsckKilledError{signal: ws.Signal()}
	}
	return ws.ExitStatus(), nil
}

// e2fsckKilledError reports that e2fsck ended by a signal (a crash on a crafted image, the
// OOM killer): it may have written fixes before, unlike a failure to start it.
type e2fsckKilledError struct {
	signal unix.Signal
}

// Error implements error.
func (e e2fsckKilledError) Error() string {
	return fmt.Sprintf("e2fsck killed by %v", e.signal)
}

// setupRoot checks the root disk and remounts it read-write. The kernel mounts it read-only
// (vm.Cmdline), so e2fsck can check it as systemd-fsck does on regular systems.
//
// If e2fsck changed the mounted root or left errors on it, the VM powers off with an error
// (rootFsckError) and the next start finds a clean disk. Otherwise remaining problems are
// warnings; the root disk is disposable and recreated by every build.
func setupRoot(logger *slog.Logger, r *reaper) ([]string, error) {
	var warnings []string
	dev, err := findDiskBySerial(seed.RootSerial)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("filesystem check of the root disk: %v", err))
	} else {
		code, err := runE2fsck(r, dev)
		var killed e2fsckKilledError
		switch {
		case errors.As(err, &killed):
			// It may have changed the mounted root: remounting it read-write over stale
			// kernel state could make it worse, and the root disk is disposable.
			return nil, fmt.Errorf("filesystem check of the root disk %s: %w; the VM powers off, "+
				"rebuild the root disk with 'kastl restart --rebuild' if this repeats", dev, err)
		case err != nil:
			warnings = append(warnings, fmt.Sprintf("filesystem check of %s: %v", dev, err))
		default:
			err = rootFsckError(dev, code)
			if err != nil {
				return nil, err
			}
			info, warning := fsckResult(code, "rebuild the root disk with 'kastl restart --rebuild'")
			if info != "" {
				logger.Info(info, "device", dev)
			}
			if warning != "" {
				warnings = append(warnings, fmt.Sprintf("filesystem check of %s: %s", dev, warning))
			}
		}
	}

	err = unix.Mount("", "/", "", unix.MS_REMOUNT, "")
	if err != nil {
		return warnings, fmt.Errorf("remount / read-write: %w", err)
	}
	return warnings, nil
}

// rootFsckError returns an error if the e2fsck exit code of the read-only mounted root disk
// kastl means that the VM must power off instead of remounting the root read-write, else nil.
//
// The failure bits (fsckFailed) do not change this decision: e2fsck also fails after it
// wrote fixes (a fatal error exits 8 plus the bits gathered so far, e.g. 10, 11, 12, 14 or
// 15; a cancel 32 plus the reboot bit). The VM powers off if
//   - the reboot bit is set (2, 3, 6, 7, …): e2fsck repaired the mounted root, and stale
//     kernel caches could overwrite the repairs (a reboot would end the VMM anyway, see
//     --guest-reset-action);
//   - the uncorrected bit is set (4, …): e2fsck -p stops at the first error it cannot fix,
//     but may have written fixes before; remounting read-write over stale kernel state
//     could make it worse;
//   - the corrected bit is set together with a failure bit (9, 33, …): fixes were written
//     to the mounted disk before e2fsck failed.
//
// A plain 1 and failures of e2fsck that changed nothing (8, 16, 32, 128 and their
// combinations without 1, 2 or 4) continue the boot (info resp. warning by fsckResult).
func rootFsckError(dev string, code int) error {
	var failed string
	if code&fsckFailed != 0 {
		failed = ", then e2fsck failed: " + fsckFailure(code)
	}
	const rebuild = "the VM powers off, rebuild the root disk with 'kastl restart --rebuild'"
	switch {
	case code&fsckReboot != 0 && code&fsckUncorrected != 0:
		return fmt.Errorf("e2fsck repaired the mounted root disk %s, but errors remain%s (exit code %d); %s",
			dev, failed, code, rebuild)
	case code&fsckReboot != 0:
		return fmt.Errorf("e2fsck repaired the mounted root disk %s%s (exit code %d); the VM powers off, start it again",
			dev, failed, code)
	case code&fsckUncorrected != 0:
		return fmt.Errorf("e2fsck found errors on the root disk %s it could not correct%s (exit code %d); %s",
			dev, failed, code, rebuild)
	case code&fsckCorrected != 0 && code&fsckFailed != 0:
		return fmt.Errorf("e2fsck changed the mounted root disk %s%s (exit code %d); %s", dev, failed, code, rebuild)
	default:
		return nil
	}
}

// checkFilesystem runs "e2fsck -p" on the unmounted data disk kastl, as systemd-fsck does before
// mounting. The disk is mounted even if errors remain, so the user can still reach the data;
// remaining problems are returned as warnings.
func checkFilesystem(logger *slog.Logger, r *reaper, dev string) []string {
	code, err := runE2fsck(r, dev)
	if err != nil {
		return []string{fmt.Sprintf("filesystem check of %s: %v", dev, err)}
	}

	info, warning := fsckResult(code, "run e2fsck -f on the data disk")
	if info != "" {
		logger.Info(info, "device", dev)
	}
	if warning != "" {
		return []string{fmt.Sprintf("filesystem check of %s: %s", dev, warning)}
	}
	return nil
}

// fsckResult interprets an e2fsck exit code (a bit mask, see e2fsck(8)) and returns an
// informational message and a warning, each possibly empty. repair tells the user how to
// fix uncorrected errors.
//
// If e2fsck itself failed (operational or usage error, cancelled, library error), the
// filesystem was not (fully) checked: this is reported as such, not as filesystem errors,
// together with the corrections and uncorrected errors e2fsck reported before it failed.
func fsckResult(code int, repair string) (info, warning string) {
	switch {
	case code == 0:
		return "", ""
	case code&fsckFailed != 0:
		warning = "e2fsck failed: " + fsckFailure(code)
		if code&(fsckCorrected|fsckReboot) != 0 {
			warning += "; some errors were corrected"
		}
		if code&fsckUncorrected != 0 {
			warning += "; uncorrected errors remain, " + repair
		}
		return "", fmt.Sprintf("%s (exit code %d)", warning, code)
	case code&fsckUncorrected != 0:
		return "", fmt.Sprintf("uncorrected errors (exit code %d), %s", code, repair)
	case code == fsckCorrected:
		return "filesystem errors corrected", ""
	case code&fsckReboot != 0:
		return "", fmt.Sprintf("errors corrected, a reboot is recommended (exit code %d)", code)
	default:
		return "", fmt.Sprintf("unexpected exit code %d", code)
	}
}

// fsckFailure describes the failure bits (fsckFailed) set in an e2fsck exit code.
func fsckFailure(code int) string {
	var reasons []string
	if code&fsckOperational != 0 {
		reasons = append(reasons, "operational error")
	}
	if code&fsckUsage != 0 {
		reasons = append(reasons, "usage or syntax error")
	}
	if code&fsckCancelled != 0 {
		reasons = append(reasons, "cancelled")
	}
	if code&fsckLibrary != 0 {
		reasons = append(reasons, "shared library error")
	}
	return strings.Join(reasons, ", ")
}

// initDataDisk copies the content of src onto the data disk mounted at dst and writes the
// init marker. It is restartable: src is first copied into a temporary directory on the
// disk, which is marked complete and only then moved into place entry by entry. An
// interrupted copy is discarded and repeated; an interrupted move is resumed. Entries
// that already exist on the disk are never overwritten.
func initDataDisk(src, dst string) error {
	tmp := filepath.Join(dst, dataInitTemp)
	complete := filepath.Join(tmp, dataInitComplete)

	// The temporary copy must be a real directory: a symlink planted by the login user
	// would make root read (and move from) a directory of its choice.
	info, err := os.Lstat(tmp)
	if err == nil && !info.IsDir() {
		err = os.Remove(tmp)
		if err != nil {
			return fmt.Errorf("remove %s: %w", tmp, err)
		}
	}
	_, err = os.Lstat(complete)
	if errors.Is(err, os.ErrNotExist) {
		err = os.RemoveAll(tmp)
		if err != nil {
			return fmt.Errorf("remove partial copy %s: %w", tmp, err)
		}
		err = os.Mkdir(tmp, 0o700)
		if err != nil {
			return fmt.Errorf("create %s: %w", tmp, err)
		}
		err = copyTree(src, tmp)
		if err != nil {
			return err
		}
		err = writeSynced(complete)
		if err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("stat %s: %w", complete, err)
	}

	entries, err := os.ReadDir(tmp)
	if err != nil {
		return fmt.Errorf("list %s: %w", tmp, err)
	}
	for _, e := range entries {
		if e.Name() == dataInitComplete {
			continue
		}
		target := filepath.Join(dst, e.Name())
		_, err = os.Lstat(target)
		if err == nil {
			continue // Moved by an interrupted earlier run, or created by the user.
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat %s: %w", target, err)
		}
		err = os.Rename(filepath.Join(tmp, e.Name()), target)
		if err != nil {
			return fmt.Errorf("move %s into place: %w", e.Name(), err)
		}
	}

	err = writeSynced(filepath.Join(dst, dataInitMarker))
	if err != nil {
		return err
	}
	err = os.RemoveAll(tmp)
	if err != nil {
		return fmt.Errorf("remove %s: %w", tmp, err)
	}
	return nil
}

// writeSynced creates an empty marker file and syncs the filesystem, so the marker is
// only visible after everything written before it is durable.
func writeSynced(path string) error {
	unix.Sync()
	err := writeMarker(path)
	if err != nil {
		return err
	}
	unix.Sync()
	return nil
}

// writeMarker creates path as an empty regular file, replacing whatever is there, and
// never through a symlink (the data disk's top level is writable by the login user).
func writeMarker(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	return unix.Close(fd)
}

// makeMountsShared marks all mounts as shared, as systemd does on regular systems.
// Rootless podman needs shared propagation for its mount namespaces and warns otherwise.
// It must run after setupData: MS_MOVE fails for mounts below a shared parent.
func makeMountsShared() error {
	err := unix.Mount("", "/", "", unix.MS_SHARED|unix.MS_REC, "")
	if err != nil {
		return fmt.Errorf("make / recursively shared: %w", err)
	}
	return nil
}

// copyTree copies the contents of src into dst, preserving modes, ownership and symlinks.
func copyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) && path == src {
				return filepath.SkipDir // Image without /home.
			}
			return walkErr
		}

		rel, err := filepath.Rel(src, path)
		if err != nil {
			return fmt.Errorf("relative path of %s: %w", path, err)
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)

		err = copyEntry(path, target, info)
		if err != nil {
			return err
		}

		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("stat %s: unexpected file info type %T", path, info.Sys())
		}
		err = os.Lchown(target, int(stat.Uid), int(stat.Gid))
		if err != nil {
			return fmt.Errorf("chown %s: %w", target, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			// Chmod after chown: chown clears setuid/setgid bits.
			err = os.Chmod(target, info.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid|os.ModeSticky))
			if err != nil {
				return fmt.Errorf("chmod %s: %w", target, err)
			}
		}
		return nil
	})
}

// copyEntry creates a single directory, symlink or regular file at target.
func copyEntry(path, target string, info os.FileInfo) error {
	switch {
	case info.IsDir():
		err := os.Mkdir(target, 0o700)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create %s: %w", target, err)
		}
	case info.Mode()&os.ModeSymlink != 0:
		link, err := os.Readlink(path)
		if err != nil {
			return fmt.Errorf("read link %s: %w", path, err)
		}
		err = os.Symlink(link, target)
		if err != nil {
			return fmt.Errorf("create link %s: %w", target, err)
		}
	case info.Mode().IsRegular():
		err := copyRegular(path, target)
		if err != nil {
			return err
		}
	default:
		// Sockets, devices and FIFOs are not expected in /home and are skipped.
	}
	return nil
}

// copyRegular copies a regular file.
func copyRegular(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer func() {
		_ = in.Close() // Read-only file.
	}()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}

	_, err = io.Copy(out, in)
	if err != nil {
		_ = out.Close() // The copy error takes precedence.
		return fmt.Errorf("copy %s: %w", src, err)
	}

	err = out.Close()
	if err != nil {
		return fmt.Errorf("close %s: %w", dst, err)
	}
	return nil
}

// setupShares mounts the virtiofs shares and returns the mounted ones. Failures do not
// abort the boot; they are returned as warnings and reported to the host through the
// health endpoint. repoDir is the guest repository copy ("" if unknown).
func setupShares(logger *slog.Logger, mounts []seed.Mount, user *guestUser, repoDir string) ([]mountedShare, []string) {
	var (
		mounted  []mountedShare
		warnings []string
	)
	for _, m := range mounts {
		err := checkShareTarget(m, user.Home, repoDir)
		if err != nil {
			logger.Error("mount share refused", "tag", m.Tag, "target", m.Path(), "err", err)
			warnings = append(warnings, fmt.Sprintf("mount %s: %v", m.Path(), err))
			continue
		}
		target, mountID, err := mountShare(m, user)
		if err != nil {
			logger.Error("mount share failed", "tag", m.Tag, "target", m.Path(), "err", err)
			warnings = append(warnings, fmt.Sprintf("mount %s: %v", m.Path(), err))
			continue
		}
		logger.Info("mounted share", "tag", m.Tag, "target", m.Path(), "readOnly", m.ReadOnly)
		mounted = append(mounted, mountedShare{Tag: m.Tag, Target: target, MountID: mountID, ReadOnly: m.ReadOnly})
	}
	return mounted, warnings
}

// mountShare mounts a single virtiofs share and returns its absolute mount point and the
// unique ID of the new mount.
func mountShare(m seed.Mount, user *guestUser) (string, uint64, error) {
	target, fd, err := prepareMountPoint(m, user)
	if err != nil {
		return "", 0, fmt.Errorf("create mount point: %w", err)
	}
	defer func() {
		_ = unix.Close(fd) // O_PATH descriptor; the mount keeps its own reference.
	}()

	var flags uintptr = unix.MS_NODEV | unix.MS_NOSUID
	if m.ReadOnly {
		flags |= unix.MS_RDONLY
	}
	// Mount onto the opened directory itself: the path below the user's home could have
	// been changed to a symlink since it was checked.
	err = unix.Mount(m.Tag, procFdPath(fd), "virtiofs", flags, "")
	if err != nil {
		return "", 0, fmt.Errorf("mount virtiofs %s: %w", m.Tag, err)
	}

	// The new mount is only reachable through its path. Shares are mounted during boot,
	// before sshd and any process of the login user run, so the path cannot have changed.
	root, err := unix.Open(target, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", 0, fmt.Errorf("open mounted share %s: %w", target, err)
	}
	defer func() {
		_ = unix.Close(root) // O_PATH descriptor.
	}()
	id, err := mountIDOf(root)
	if err != nil {
		return "", 0, fmt.Errorf("mounted share %s: %w", target, err)
	}
	return target, id, nil
}

// procFdPath returns the /proc magic link of the open file descriptor fd. Mounting onto
// it mounts onto exactly the opened directory, whatever its path resolves to now.
func procFdPath(fd int) string {
	return "/proc/self/fd/" + strconv.Itoa(fd)
}

// prepareMountPoint creates the mount point and returns its absolute path and an O_PATH
// descriptor of it, which the caller must close. Directories created below the user's
// home (e.g. ~/src/<repo>/bin before the repository exists) belong to the user, so the
// user can later create the repository there.
func prepareMountPoint(m seed.Mount, user *guestUser) (string, int, error) {
	if m.HomeTarget == "" {
		if !filepath.IsAbs(m.Target) {
			return "", -1, fmt.Errorf("target %q is not absolute", m.Target)
		}
		// Walked like a home target: the login user may own directories on the way (e.g.
		// /home/<user>/cache, /var/cache/x) and replace them with symlinks to make root
		// create directories or mount the share elsewhere. Missing directories belong to root.
		target := filepath.Clean(m.Target)
		fd, err := openDirOwned("/", strings.TrimPrefix(target, "/"), -1, -1) // Created by root.
		if err != nil {
			return "", -1, err
		}
		return target, fd, nil
	}

	if !filepath.IsLocal(m.HomeTarget) {
		return "", -1, fmt.Errorf("home target %q leaves the home directory", m.HomeTarget)
	}
	if !filepath.IsAbs(user.Home) {
		return "", -1, fmt.Errorf("home directory %q of %s is not absolute", user.Home, user.Name)
	}
	rel := filepath.Clean(m.HomeTarget)
	fd, err := openDirOwned(user.Home, rel, user.UID, user.GID)
	if err != nil {
		return "", -1, err
	}
	return filepath.Join(user.Home, rel), fd, nil
}

// openDirOwned opens the directory rel below base (which must exist), creating missing
// directories owned by uid:gid (-1 keeps the creator, root), and returns an O_PATH
// descriptor of it. Existing directories are left unchanged.
//
// base belongs to the login user, who could replace any component of rel with a symlink
// (e.g. to /etc) to make root create directories or mount a share there. The path is
// therefore walked one component at a time with openat2 and RESOLVE_NO_SYMLINKS, relative
// to the descriptor of the previous component; a symlink anywhere below base is an error.
func openDirOwned(base, rel string, uid, gid int) (int, error) {
	if !filepath.IsLocal(rel) {
		return -1, fmt.Errorf("path %q leaves %s", rel, base)
	}

	dir, err := unix.Open(base, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open %s: %w", base, err)
	}

	path := base
	for _, elem := range strings.Split(rel, string(filepath.Separator)) {
		path = filepath.Join(path, elem)
		next, err := openChildOwned(dir, elem, uid, gid)
		_ = unix.Close(dir) // O_PATH descriptor of the parent, no longer needed.
		if err != nil {
			return -1, fmt.Errorf("%s: %w", path, err)
		}
		dir = next
	}
	return dir, nil
}

// openChildOwned opens the directory name in the directory dir without following
// symlinks and returns an O_PATH descriptor of it. A missing directory is created and
// chowned to uid:gid.
func openChildOwned(dir int, name string, uid, gid int) (int, error) {
	// mkdirat never follows a symlink in the last component: an existing symlink is EEXIST.
	err := unix.Mkdirat(dir, name, 0o755)
	created := err == nil
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return -1, fmt.Errorf("create: %w", err)
	}

	fd, err := unix.Openat2(dir, name, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return -1, fmt.Errorf("open: %w", err)
	}
	if !created {
		return fd, nil
	}

	// Chown through the descriptor, never by path: it is the directory just created, or
	// one the user moved here since, which requires write access to its old parent.
	err = unix.Fchownat(fd, "", uid, gid, unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW)
	if err != nil {
		_ = unix.Close(fd) // O_PATH descriptor; the chown error takes precedence.
		return -1, fmt.Errorf("chown: %w", err)
	}
	return fd, nil
}

// protectedRepoDirs are the directories of the guest repository a share must not be
// mounted on or into: .git is what the host fetches, .kastl holds the VM's config.
func protectedRepoDirs() []string {
	return []string{".git", ".kastl"}
}

// checkShareTarget returns an error if the mount point of m would hide the home directory
// of the login user (home) or the guest repository copy (repoDir, "" if unknown), or lies
// in the repository's .git or .kastl. The host validates targets without knowing the real
// home and repository paths (it assumes /home/<user>/src/<repo>), so this is checked
// again here.
func checkShareTarget(m seed.Mount, home, repoDir string) error {
	target := filepath.Clean(m.Target)
	if m.HomeTarget != "" {
		target = filepath.Join(home, m.HomeTarget)
	}
	if isBelowOrSame(home, target) {
		return fmt.Errorf("target %s would hide the home directory %s", target, home)
	}
	if isBelowOrSame(target, seed.RuntimeMountDir) || isBelowOrSame(seed.RuntimeMountDir, target) {
		return fmt.Errorf("target %s is or holds %s, where 'kastl mount' mounts", target, seed.RuntimeMountDir)
	}
	if repoDir == "" {
		return nil
	}
	if isBelowOrSame(repoDir, target) {
		return fmt.Errorf("target %s would hide the repository copy %s", target, repoDir)
	}
	if !isBelowOrSame(target, repoDir) {
		return nil
	}
	rel, err := filepath.Rel(repoDir, target)
	if err != nil {
		return fmt.Errorf("target %s: %w", target, err)
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	if slices.Contains(protectedRepoDirs(), first) {
		return fmt.Errorf("target %s is inside the repository's %s directory", target, first)
	}
	return nil
}

// isBelowOrSame reports whether the clean absolute path is dir or below it.
func isBelowOrSame(path, dir string) bool {
	return path == dir || dir == "/" || strings.HasPrefix(path, dir+"/")
}
