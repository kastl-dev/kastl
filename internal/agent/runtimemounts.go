package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/seed"
)

const (
	// runtimeTagTimeout is how long the agent waits for a hot-plugged share to show up.
	runtimeTagTimeout = 10 * time.Second
	// maxRuntimeMountRequestBytes bounds the body of the mount endpoint.
	maxRuntimeMountRequestBytes = 1 << 10
	// pciSlotsDir lists the hot-plug slots; without PCI hot-plug in the kernel it is missing.
	pciSlotsDir = "/sys/bus/pci/slots"
	// virtiofsSysfsDir lists the virtiofs devices with their tags.
	virtiofsSysfsDir = "/sys/fs/virtiofs"
)

// errMountBusy reports a runtime mount that is in use (see runtimeMounts.unmount).
var errMountBusy = errors.New("the mount is in use in the VM")

// HotplugResponse is the answer of GET /v1/mounts/hotplug.
type HotplugResponse struct {
	// Supported is set if the agent can mount shares added while the VM runs.
	Supported bool `json:"supported"`
	// Reason says why not.
	Reason string `json:"reason,omitempty"`
}

// RuntimeMountRequest is the body of POST /v1/mounts.
type RuntimeMountRequest struct {
	// Tag is the virtiofs tag of the hot-plugged device (seed.RuntimeMountTag).
	Tag string `json:"tag"`
	// Name is the directory below seed.RuntimeMountDir.
	Name string `json:"name"`
}

// RuntimeMountResponse is the answer of POST /v1/mounts.
type RuntimeMountResponse struct {
	Target string `json:"target"`
}

// runtimeMounter mounts and unmounts virtiofs shares; an interface for tests.
type runtimeMounter interface {
	// tagPresent reports whether a virtiofs device with the tag exists.
	tagPresent(tag string) bool
	// mount mounts the tag read-only at dir/name (dir is the runtime mount directory) and
	// returns the unique ID of the new mount.
	mount(tag, name string) (uint64, error)
	// unmount unmounts dir/name; force detaches it lazily.
	unmount(name string, force bool) error
}

// runtimeMounts mounts the shares the host adds while the VM runs ('kastl mount') below
// seed.RuntimeMountDir. The host decides everything; the agent only reports what it did,
// and the host cleans up on its own whatever the answer is.
type runtimeMounts struct {
	mx      sync.Mutex
	logger  *slog.Logger
	changes *hostChanges
	mounter runtimeMounter
	// ready is "" once the tmpfs below seed.RuntimeMountDir is mounted and the kernel has
	// hot-plug slots, else the reason why runtime mounts do not work.
	notReady string
	// mounts maps the names of the mounted shares to their tags.
	mounts map[string]string

	tagTimeout time.Duration
	pollEvery  time.Duration
}

// setupRuntimeMounts mounts the tmpfs for runtime mounts at seed.RuntimeMountDir and checks
// for PCI hot-plug. Failures make runtime mounts unavailable; they are reported to the host
// when it asks, never at boot.
func setupRuntimeMounts(logger *slog.Logger, changes *hostChanges) *runtimeMounts {
	logger = logger.With("component", "runtime-mounts")
	r := &runtimeMounts{
		logger:     logger,
		changes:    changes,
		mounts:     map[string]string{},
		tagTimeout: runtimeTagTimeout,
		pollEvery:  50 * time.Millisecond,
	}
	mountID, err := mountRuntimeDir(seed.RuntimeMountDir)
	if err != nil {
		logger.Warn("runtime mounts unavailable", "err", err)
		r.notReady = err.Error()
		return r
	}
	r.mounter = &kernelMounter{dir: seed.RuntimeMountDir, dirMountID: mountID}
	r.notReady = hotplugMissing(pciSlotsDir)
	return r
}

// mountRuntimeDir mounts a small root-owned tmpfs at dir, so its mount points are empty and
// only root can create them. It returns the unique ID of the tmpfs mount.
func mountRuntimeDir(dir string) (uint64, error) {
	// Missing directories are created by root; a symlink on the way is refused.
	fd, err := openDirOwned("/", strings.TrimPrefix(filepath.Clean(dir), "/"), -1, -1)
	if err != nil {
		return 0, fmt.Errorf("create %s: %w", dir, err)
	}
	defer func() {
		_ = unix.Close(fd) // O_PATH descriptor; the mount keeps its own reference.
	}()
	err = unix.Mount("kastl-mounts", procFdPath(fd), "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "mode=0755,size=64k")
	if err != nil {
		return 0, fmt.Errorf("mount tmpfs at %s: %w", dir, err)
	}
	// Mounted at boot, before any process of the login user runs: the path is the new mount.
	root, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", dir, err)
	}
	defer func() {
		_ = unix.Close(root) // O_PATH descriptor.
	}()
	return mountIDOf(root)
}

// hotplugMissing returns why the kernel cannot hot-plug PCI devices, or "" if it can: with
// PCI hot-plug the ACPI driver registers one slot per device position.
func hotplugMissing(slotsDir string) string {
	entries, err := os.ReadDir(slotsDir)
	if err != nil || len(entries) == 0 {
		return "the guest kernel has no PCI hot-plug (a custom vm.kernel?)"
	}
	return ""
}

// hotplug reports whether runtime mounts work.
func (r *runtimeMounts) hotplug() HotplugResponse {
	r.mx.Lock()
	defer r.mx.Unlock()
	return HotplugResponse{Supported: r.notReady == "", Reason: r.notReady}
}

// mount waits for the hot-plugged share with the tag and mounts it read-only as name.
func (r *runtimeMounts) mount(tag, name string) (string, error) {
	if !seed.ValidRuntimeMountTag(tag) {
		return "", fmt.Errorf("invalid tag %q", tag)
	}
	err := seed.ValidateRuntimeMountName(name)
	if err != nil {
		return "", err
	}

	r.mx.Lock()
	defer r.mx.Unlock()
	if r.notReady != "" {
		return "", errors.New(r.notReady)
	}
	r.dropRemovedLocked()
	if _, ok := r.mounts[name]; ok {
		return "", fmt.Errorf("%s is mounted already", name)
	}
	for _, other := range r.mounts {
		if other == tag {
			return "", fmt.Errorf("the share %s is mounted already", tag)
		}
	}

	deadline := time.Now().Add(r.tagTimeout)
	for !r.mounter.tagPresent(tag) {
		if time.Now().After(deadline) {
			return "", fmt.Errorf("the share %s did not appear in the VM within %s", tag, r.tagTimeout)
		}
		time.Sleep(r.pollEvery)
	}

	mountID, err := r.mounter.mount(tag, name)
	if err != nil {
		return "", err
	}
	target := filepath.Join(seed.RuntimeMountDir, name)
	r.mounts[name] = tag
	r.changes.add(mountedShare{Tag: tag, Target: target, MountID: mountID, ReadOnly: true})
	r.logger.Info("mounted runtime share", "tag", tag, "target", target)
	return target, nil
}

// unmount unmounts the runtime mount name. It refuses a mount in use unless force is set
// (then it detaches it lazily). The check runs in the VM: it is advisory for the host.
func (r *runtimeMounts) unmount(name string, force bool) error {
	err := seed.ValidateRuntimeMountName(name)
	if err != nil {
		return err
	}
	r.mx.Lock()
	defer r.mx.Unlock()
	tag, ok := r.mounts[name]
	if !ok {
		return notMountedError{name: name}
	}
	err = r.mounter.unmount(name, force)
	if err != nil {
		return err
	}
	delete(r.mounts, name)
	r.changes.remove(tag)
	r.logger.Info("unmounted runtime share", "tag", tag, "name", name, "force", force)
	return nil
}

// dropRemovedLocked forgets the mounts whose device is gone and detaches their dead mount
// points. The host removes a device without asking the agent when it does not answer in
// time, fails, or virtiofsd ended (cleanup never depends on the guest); the kernel then
// removes the tag from sysfs at once (virtio_fs_remove), even while it is still mounted.
// Without this the name stayed taken until the VM restarts. r.mx must be held.
func (r *runtimeMounts) dropRemovedLocked() {
	for name, tag := range r.mounts {
		if r.mounter.tagPresent(tag) {
			continue
		}
		err := r.mounter.unmount(name, true)
		if err != nil {
			// The name stays taken: mounting over a mount point that is still attached
			// would fail anyway.
			r.logger.Warn("detach runtime share whose device is gone", "tag", tag, "name", name, "err", err)
			continue
		}
		delete(r.mounts, name)
		r.changes.remove(tag)
		r.logger.Info("dropped runtime share whose device is gone", "tag", tag, "name", name)
	}
}

// notMountedError reports an unknown runtime mount.
type notMountedError struct{ name string }

func (e notMountedError) Error() string { return fmt.Sprintf("%s is not mounted", e.name) }

// handlers registers the endpoints of runtime mounts.
func (r *runtimeMounts) handlers(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/mounts/hotplug", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, r.logger, r.hotplug())
	})
	mux.HandleFunc("POST /v1/mounts", func(w http.ResponseWriter, req *http.Request) {
		var body RuntimeMountRequest
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxRuntimeMountRequestBytes)).Decode(&body)
		if err != nil {
			http.Error(w, "invalid mount request", http.StatusBadRequest)
			return
		}
		target, err := r.mount(body.Tag, body.Name)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, r.logger, RuntimeMountResponse{Target: target})
	})
	mux.HandleFunc("DELETE /v1/mounts/{name}", func(w http.ResponseWriter, req *http.Request) {
		err := r.unmount(req.PathValue("name"), req.URL.Query().Get("force") == "1")
		var notFound notMountedError
		switch {
		case err == nil:
			w.WriteHeader(http.StatusNoContent)
		case errors.As(err, &notFound):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, errMountBusy):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		}
	})
}

// writeJSON writes v as the JSON body of a response.
func writeJSON(w http.ResponseWriter, logger *slog.Logger, v any) {
	w.Header().Set("Content-Type", "application/json")
	err := json.NewEncoder(w).Encode(v)
	if err != nil {
		logger.Warn("write response", "err", err)
	}
}

// kernelMounter mounts with the new mount API below dir.
type kernelMounter struct {
	dir        string
	dirMountID uint64
	sysfsDir   string // "" is virtiofsSysfsDir.
}

func (m *kernelMounter) tagPresent(tag string) bool {
	sysfs := m.sysfsDir
	if sysfs == "" {
		sysfs = virtiofsSysfsDir
	}
	entries, err := os.ReadDir(sysfs)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(sysfs, entry.Name(), "tag"))
		if err == nil && strings.TrimSpace(string(data)) == tag {
			return true
		}
	}
	return false
}

// mount creates the mount detached (fsopen, fsmount) and attaches it to the directory
// created in the runtime tmpfs, both by descriptor: the login user may run processes now,
// but cannot write to the root-owned tmpfs, and no path is resolved twice.
func (m *kernelMounter) mount(tag, name string) (uint64, error) {
	dir, err := unix.Open(m.dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", m.dir, err)
	}
	defer func() {
		_ = unix.Close(dir) // O_PATH descriptor.
	}()
	err = checkMountRoot(dir, m.dirMountID)
	if err != nil {
		return 0, fmt.Errorf("%s is no longer kastl's tmpfs: %w", m.dir, err)
	}

	fsfd, err := unix.Fsopen("virtiofs", unix.FSOPEN_CLOEXEC)
	if err != nil {
		return 0, fmt.Errorf("fsopen virtiofs: %w", err)
	}
	defer func() {
		_ = unix.Close(fsfd) // The mount keeps its own reference.
	}()
	err = unix.FsconfigSetString(fsfd, "source", tag)
	if err == nil {
		err = unix.FsconfigCreate(fsfd)
	}
	if err != nil {
		return 0, fmt.Errorf("configure virtiofs %s: %w", tag, err)
	}
	mnt, err := unix.Fsmount(fsfd, unix.FSMOUNT_CLOEXEC, unix.MOUNT_ATTR_RDONLY|unix.MOUNT_ATTR_NOSUID|unix.MOUNT_ATTR_NODEV)
	if err != nil {
		return 0, fmt.Errorf("mount virtiofs %s: %w", tag, err)
	}
	defer func() {
		_ = unix.Close(mnt) // Attached below; a detached mount goes away with it.
	}()

	err = unix.Mkdirat(dir, name, 0o755)
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return 0, fmt.Errorf("create %s/%s: %w", m.dir, name, err)
	}
	target, err := unix.Openat2(dir, name, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return 0, fmt.Errorf("open %s/%s: %w", m.dir, name, err)
	}
	defer func() {
		_ = unix.Close(target) // O_PATH descriptor.
	}()
	err = unix.MoveMount(mnt, "", target, "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH)
	if err != nil {
		return 0, fmt.Errorf("attach %s at %s/%s: %w", tag, m.dir, name, err)
	}
	return mountIDOf(mnt)
}

func (m *kernelMounter) unmount(name string, force bool) error {
	target := filepath.Join(m.dir, name)
	flags := unix.UMOUNT_NOFOLLOW
	if force {
		flags |= unix.MNT_DETACH
	}
	err := unix.Unmount(target, flags)
	if errors.Is(err, unix.EBUSY) {
		return errMountBusy
	}
	if err != nil {
		return fmt.Errorf("unmount %s: %w", target, err)
	}
	_ = unix.Rmdir(target) // Empty mount point in the tmpfs; a leftover only costs a name.
	return nil
}
