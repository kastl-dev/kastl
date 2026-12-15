package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/desertbit/closer/v4"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/fswatch"
)

const (
	// maxChangesRequestBytes bounds the body of the changes endpoint. The host sends at
	// most 1000 events per request.
	maxChangesRequestBytes = 8 << 20
	// echoWindow is how long a change the guest made on a writable share suppresses
	// host events for the same path: the host sees the guest's own changes too and
	// reports them back within its batch delay.
	echoWindow = 2 * time.Second
	// echoPruneThreshold is the number of remembered paths above which old ones are dropped.
	echoPruneThreshold = 4096
)

// errNotifyUnsupported reports a guest kernel without the virtiofs notify patch.
var errNotifyUnsupported = errors.New("kernel does not support FUSE_IOC_REMOTE_NOTIFY")

// mountedShare is a virtiofs share mounted in the guest.
type mountedShare struct {
	Tag    string
	Target string
	// MountID is the unique ID of the mount (statx STATX_MNT_ID_UNIQUE).
	MountID  uint64
	ReadOnly bool
}

// changesRequest is the body of the changes endpoint.
type changesRequest struct {
	// Tag is the virtiofs tag of the share.
	Tag    string          `json:"tag"`
	Events []fswatch.Event `json:"events"`
}

// changeNotifier replays host changes in a share.
type changeNotifier interface {
	// Notify reports the change mask (IN_* bits) of the entry name in the directory dir,
	// both relative to the share root. An empty name reports a change of dir itself.
	Notify(dir, name string, mask, cookie uint32) error
}

// changeShare is the state of a share for applying host changes.
type changeShare struct {
	mx          sync.Mutex
	notifier    changeNotifier
	echoes      *echoFilter // nil for read-only shares, which the guest cannot change.
	unsupported bool
}

// hostChanges applies changes the host made on the shares, which virtiofs does not
// report to the guest: the guest kernel drops its cached state and notifies the file
// watchers (inotify, fanotify) in the guest.
type hostChanges struct {
	logger *slog.Logger
	// mx guards shares: runtime mounts come and go while the VM runs.
	mx     sync.RWMutex
	shares map[string]*changeShare
}

// newHostChanges prepares the mounted shares for host changes. On writable shares it
// watches the guest's own changes to suppress their echo from the host.
func newHostChanges(logger *slog.Logger, mounted []mountedShare) *hostChanges {
	logger = logger.With("component", "host-changes")
	c := &hostChanges{logger: logger, shares: make(map[string]*changeShare)}
	for _, m := range mounted {
		c.add(m)
	}
	return c
}

// add prepares a mounted share for host changes (also one mounted while the VM runs).
func (c *hostChanges) add(m mountedShare) {
	notifier := fuseNotifier{root: m.Target, mountID: m.MountID}
	share := &changeShare{notifier: notifier}
	c.mx.Lock()
	c.shares[m.Tag] = share
	c.mx.Unlock()

	err := notifier.probe()
	if err != nil {
		share.mx.Lock()
		share.unsupported = true
		share.mx.Unlock()
		c.logger.Warn("host changes are not reported to file watchers in the guest", "target", m.Target, "err", err)
		return
	}
	if !m.ReadOnly {
		share.echoes = newEchoFilter(echoWindow, time.Now)
		watchGuestChanges(c.logger, m.Target, share.echoes)
	}
}

// remove forgets the share with the tag (an unmounted runtime mount).
func (c *hostChanges) remove(tag string) {
	c.mx.Lock()
	defer c.mx.Unlock()
	delete(c.shares, tag)
}

// share returns the share with the tag.
func (c *hostChanges) share(tag string) (*changeShare, bool) {
	c.mx.RLock()
	defer c.mx.RUnlock()
	share, ok := c.shares[tag]
	return share, ok
}

// watchGuestChanges feeds the changes the guest makes below target into echoes. The
// watch runs until the guest powers off; failures only disable the echo suppression.
func watchGuestChanges(logger *slog.Logger, target string, echoes *echoFilter) {
	tree, err := fswatch.NewTree(closer.New(), target, logger)
	if err != nil {
		logger.Warn("watch share for echo suppression failed", "target", target, "err", err)
		return
	}
	go func() {
		for batch := range tree.Events() {
			echoes.observe(batch)
		}
	}()
}

// handler returns the handler of the changes endpoint.
func (c *hostChanges) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var body changesRequest
		err := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxChangesRequestBytes)).Decode(&body)
		if err != nil {
			http.Error(w, "invalid changes request", http.StatusBadRequest)
			return
		}
		for _, ev := range body.Events {
			if !validChangeEvent(ev) {
				http.Error(w, fmt.Sprintf("invalid change event %+v", ev), http.StatusBadRequest)
				return
			}
		}

		share, ok := c.share(body.Tag)
		if !ok {
			http.Error(w, "unknown share", http.StatusNotFound)
			return
		}
		err = c.apply(share, body.Events)
		if errors.Is(err, errNotifyUnsupported) {
			http.Error(w, err.Error(), http.StatusNotImplemented)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// validChangeEvent reports whether ev has a path inside the share and a supported mask.
func validChangeEvent(ev fswatch.Event) bool {
	if ev.IsRescan() {
		return ev.Path == "" || validChangePath(ev.Path)
	}
	events := ev.Mask &^ unix.IN_ISDIR
	return validChangePath(ev.Path) && events != 0 && events&^fswatch.Events == 0
}

// validChangePath reports whether p is a clean, slash separated path below the share root.
func validChangePath(p string) bool {
	return p != "" && path.Clean(p) == p && filepath.IsLocal(p) && !strings.ContainsRune(p, 0)
}

// apply replays the events in order. Echoes of the guest's own changes are skipped.
// Entries that no longer exist are skipped as well.
func (c *hostChanges) apply(share *changeShare, events []fswatch.Event) error {
	share.mx.Lock()
	defer share.mx.Unlock()
	if share.unsupported {
		return errNotifyUnsupported
	}

	for _, ev := range events {
		if !ev.IsRescan() && share.echoes != nil && share.echoes.isEcho(ev.Path) {
			continue
		}

		err := c.notify(share, ev)
		if errors.Is(err, errNotifyUnsupported) {
			share.unsupported = true
			c.logger.Warn("host changes are not reported to file watchers in the guest", "err", err)
			return err
		}
		if err != nil {
			c.logger.Debug("apply host change failed", "path", ev.Path, "mask", ev.Mask, "err", err)
		}
	}
	return nil
}

// notify replays a single event. A Rescan is reported as an attribute change of the
// directory itself; the kernel passes it on to watchers of the parent as well.
func (c *hostChanges) notify(share *changeShare, ev fswatch.Event) error {
	// The guest watch sees the replayed event (a Rescan in the parent directory) and
	// must not take it for a change of the guest.
	if share.echoes != nil && ev.Path != "" {
		share.echoes.markInjected(ev.Path)
	}

	if ev.IsRescan() {
		return share.notifier.Notify(ev.Path, "", unix.IN_ATTRIB, 0)
	}
	dir, name := fswatch.Split(ev.Path)
	return share.notifier.Notify(dir, name, ev.Mask, ev.Cookie)
}

// echoFilter remembers the paths the guest changed recently on a writable share, so the
// host's report of these changes is not replayed a second time.
type echoFilter struct {
	mx     sync.Mutex
	window time.Duration
	now    func() time.Time
	// local holds the guest's own changes, injected the replayed host changes, which
	// the guest watch sees as well and which must not count as the guest's own.
	local    map[string]time.Time
	injected map[string]time.Time
}

// newEchoFilter returns a filter remembering changes for window.
func newEchoFilter(window time.Duration, now func() time.Time) *echoFilter {
	return &echoFilter{
		window:   window,
		now:      now,
		local:    make(map[string]time.Time),
		injected: make(map[string]time.Time),
	}
}

// observe records changes seen in the guest, except those replayed from the host.
func (f *echoFilter) observe(events []fswatch.Event) {
	f.mx.Lock()
	defer f.mx.Unlock()

	now := f.now()
	for _, ev := range events {
		if ev.IsRescan() {
			continue
		}
		if f.recent(f.injected, ev.Path, now) {
			continue
		}
		f.local[ev.Path] = now
	}
	f.prune(f.local, now)
}

// markInjected records that a host change of p is about to be replayed in the guest.
func (f *echoFilter) markInjected(p string) {
	f.mx.Lock()
	defer f.mx.Unlock()

	now := f.now()
	f.injected[p] = now
	f.prune(f.injected, now)
}

// isEcho reports whether the guest itself changed p recently.
func (f *echoFilter) isEcho(p string) bool {
	f.mx.Lock()
	defer f.mx.Unlock()
	return f.recent(f.local, p, f.now())
}

// recent reports whether m holds p with a time within the window before now.
func (f *echoFilter) recent(m map[string]time.Time, p string, now time.Time) bool {
	t, ok := m[p]
	return ok && now.Sub(t) < f.window
}

// prune drops entries older than the window once m grows beyond echoPruneThreshold.
func (f *echoFilter) prune(m map[string]time.Time, now time.Time) {
	if len(m) <= echoPruneThreshold {
		return
	}
	for p, t := range m {
		if now.Sub(t) >= f.window {
			delete(m, p)
		}
	}
}

// fuseRemoteNotify mirrors struct fuse_remote_notify of the guest kernel patch
// third_party/linux/patches/0001-fuse-report-host-changes-to-fsnotify.patch.
type fuseRemoteNotify struct {
	Mask   uint32
	Cookie uint32
	Name   [256]byte
}

// fuseIocRemoteNotify is _IOW(FUSE_DEV_IOC_MAGIC, 0x80, struct fuse_remote_notify).
const fuseIocRemoteNotify = 1<<30 | uint(unsafe.Sizeof(fuseRemoteNotify{}))<<16 | 229<<8 | 0x80

// fuseNotifier replays host changes with the FUSE_IOC_REMOTE_NOTIFY ioctl of the
// patched guest kernel.
type fuseNotifier struct {
	// root is the mount point of the share.
	root string
	// mountID is the unique ID of the share's mount (see checkMountRoot).
	mountID uint64
}

// Notify issues the ioctl on the directory dir. Directories that no longer exist (or
// are no directories any more) are skipped.
func (n fuseNotifier) Notify(dir, name string, mask, cookie uint32) error {
	arg := fuseRemoteNotify{Mask: mask, Cookie: cookie}
	if len(name) >= len(arg.Name) {
		return fmt.Errorf("name %q too long", name)
	}
	copy(arg.Name[:], name)

	fd, err := n.openDir(dir)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() {
		_ = unix.Close(fd) // Read-only directory.
	}()

	return remoteNotify(fd, &arg)
}

// probe checks that the kernel supports the ioctl without generating an event: the
// patched kernel rejects a name without terminating NUL with ENAMETOOLONG, an unpatched
// one passes the ioctl to virtiofsd, which fails differently.
func (n fuseNotifier) probe() error {
	fd, err := n.openDir("")
	if err != nil {
		return err
	}
	defer func() {
		_ = unix.Close(fd) // Read-only directory.
	}()

	arg := fuseRemoteNotify{Mask: unix.IN_ATTRIB}
	for i := range arg.Name {
		arg.Name[i] = 'x'
	}
	err = remoteNotify(fd, &arg)
	switch {
	case errors.Is(err, unix.ENAMETOOLONG):
		return nil
	case err == nil || errors.Is(err, errNotifyUnsupported):
		return errNotifyUnsupported
	default:
		return fmt.Errorf("%w: %w", errNotifyUnsupported, err)
	}
}

// openDir opens the directory dir of the share without leaving the share's mount,
// neither through ".." nor through symlinks. The share is reached through its mount point
// path, which the login user may be able to change (e.g. by renaming a parent directory):
// the opened root must still be the root of the mount recorded at mount time.
func (n fuseNotifier) openDir(dir string) (int, error) {
	root, err := unix.Open(n.root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open %s: %w", n.root, err)
	}
	defer func() {
		_ = unix.Close(root) // O_PATH descriptor.
	}()
	err = checkMountRoot(root, n.mountID)
	if err != nil {
		return -1, fmt.Errorf("%s: %w", n.root, err)
	}

	rel := "."
	if dir != "" {
		rel = filepath.FromSlash(dir)
	}
	fd, err := unix.Openat2(root, rel, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return -1, fmt.Errorf("open %s in %s: %w", rel, n.root, err)
	}
	return fd, nil
}

// remoteNotify issues FUSE_IOC_REMOTE_NOTIFY on the directory fd. Errors showing that
// the kernel does not know the ioctl are returned as errNotifyUnsupported.
func remoteNotify(fd int, arg *fuseRemoteNotify) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(fuseIocRemoteNotify), uintptr(unsafe.Pointer(arg)))
	switch {
	case errno == 0:
		return nil
	case errno == unix.ENOTTY || errno == unix.ENOSYS || errno == unix.EOPNOTSUPP:
		return fmt.Errorf("%w: %w", errNotifyUnsupported, errno)
	default:
		return fmt.Errorf("ioctl FUSE_IOC_REMOTE_NOTIFY: %w", errno)
	}
}

// errNotMountRoot reports a share mount point path that no longer leads to the share.
var errNotMountRoot = errors.New("no longer the root of the share's mount")

// mountIDOf returns the unique ID of the mount whose root fd is (see checkMountRoot).
func mountIDOf(fd int) (uint64, error) {
	var st unix.Statx_t
	err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID_UNIQUE, &st)
	if err != nil {
		return 0, fmt.Errorf("statx: %w", err)
	}
	if st.Mask&unix.STATX_MNT_ID_UNIQUE == 0 {
		return 0, errors.New("statx: kernel reports no unique mount ID")
	}
	if st.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 || st.Attributes&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return 0, errNotMountRoot
	}
	return st.Mnt_id, nil
}

// checkMountRoot returns an error unless fd is the root of the mount with the unique ID
// mountID. Unique mount IDs are never reused.
func checkMountRoot(fd int, mountID uint64) error {
	id, err := mountIDOf(fd)
	if err != nil {
		return err
	}
	if id != mountID {
		return errNotMountRoot
	}
	return nil
}
