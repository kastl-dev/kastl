package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/desertbit/closer/v4"

	"github.com/kastl-dev/kastl/internal/agentclient"
	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/state"
	"github.com/kastl-dev/kastl/internal/vm"
	"github.com/kastl-dev/kastl/internal/vmfs"
)

const (
	// runtimeCleanupTimeout bounds the hypervisor request of a cleanup.
	runtimeCleanupTimeout = 10 * time.Second
	// runtimeReleaseTimeout bounds the wait for the guest to release a removed device.
	runtimeReleaseTimeout = 2 * time.Second
	// runtimeEndedWarningKey is the key of the warning about runtime mounts that ended while
	// the VM ran (the guest can trigger it repeatedly: one replaced warning).
	runtimeEndedWarningKey = "runtime-mounts-ended"
)

var (
	// ErrRuntimeMountBusy is returned by unmount if the VM reports the mount in use.
	ErrRuntimeMountBusy = errors.New("the VM reports the mount in use (an advisory check in the VM); --force detaches it anyway")
	// errRuntimeMountUnknown is returned for a name that is not mounted.
	errRuntimeMountUnknown = errors.New("no such mount")
	// errRuntimeMountInvalid wraps errors in the request (name, source, limit).
	errRuntimeMountInvalid = errors.New("invalid mount")
)

// RuntimeMount is a share added while the VM runs ('kastl mount'), as the daemon lists it.
type RuntimeMount struct {
	Name string `json:"name"`
	// Source is the resolved host directory.
	Source string `json:"source"`
	// Target is the mount point in the VM (below seed.RuntimeMountDir).
	Target string `json:"target"`
}

// deviceHotplug adds and removes devices of the running VM (vm.Client).
type deviceHotplug interface {
	AddFS(ctx context.Context, id, tag, socket string) error
	RemoveDevice(ctx context.Context, id string) error
}

// guestMounts mounts and unmounts the hot-plugged shares in the guest (agentclient.Client).
// Its answers are untrusted: the daemon cleans up on its own whatever they say.
type guestMounts interface {
	Hotplug(ctx context.Context) (bool, string, error)
	MountShare(ctx context.Context, tag, name string) error
	UnmountShare(ctx context.Context, name string, force bool) error
}

// runtimeMount is a share added while the VM runs.
type runtimeMount struct {
	RuntimeMount
	// id is the device ID and virtiofs tag (seed.RuntimeMountTag), never reused.
	id         string
	socket     string
	server     *helper
	forwarding closer.Closer
	// removing is set once the share is taken down (guarded by runtimeMounts.mx): its
	// virtiofsd ending is no longer news.
	removing bool
}

// runtimeMounts manages the shares added while the VM runs: read-only, host-initiated,
// gone when the VM stops. Each is a virtiofsd plus a hot-plugged device, mounted by the
// agent below seed.RuntimeMountDir.
type runtimeMounts struct {
	// opMx serializes mount and unmount; mx guards the fields below.
	opMx   sync.Mutex
	mx     sync.Mutex
	mounts map[string]*runtimeMount
	next   int
	closed bool
	// ended counts the mounts that ended while the VM ran, for the warning.
	ended []string

	logger   *slog.Logger
	devices  deviceHotplug
	guest    guestMounts
	validate func(source string) (string, error)
	// startServer starts the virtiofsd of a share; forward forwards host changes of a share
	// until its closer closes (a child of forwarding).
	startServer func(share vmfs.Share) (*helper, error)
	forward     func(cl closer.Closer, share vmfs.Share)
	forwarding  closer.Closer
	// socket returns the virtiofsd socket of the n-th share.
	socket         func(n int) string
	file           string
	guestUID       int
	guestGID       int
	warn           func(key, text string)
	serverStopWait time.Duration
	// closing and vmmExited end the watch of a mount (see watchEnd); exitGrace is how long
	// it waits for them after virtiofsd ended.
	closing          <-chan struct{}
	vmmExited        <-chan struct{}
	exitGrace        time.Duration
	removeDeviceWait time.Duration
	// releaseWait is how long takeDown waits for the guest to release a removed device.
	releaseWait time.Duration
}

// list returns the mounts sorted by name.
func (r *runtimeMounts) list() []RuntimeMount {
	r.mx.Lock()
	defer r.mx.Unlock()
	return r.listLocked()
}

func (r *runtimeMounts) listLocked() []RuntimeMount {
	out := make([]RuntimeMount, 0, len(r.mounts))
	for _, name := range slices.Sorted(maps.Keys(r.mounts)) {
		out = append(out, r.mounts[name].RuntimeMount)
	}
	return out
}

// mount adds the host directory source as name. Every step that fails undoes the earlier
// ones without asking the guest.
func (r *runtimeMounts) mount(ctx context.Context, source, name string) (RuntimeMount, error) {
	r.opMx.Lock()
	defer r.opMx.Unlock()

	err := seed.ValidateRuntimeMountName(name)
	if err != nil {
		return RuntimeMount{}, fmt.Errorf("%w: %w", errRuntimeMountInvalid, err)
	}
	r.mx.Lock()
	closed, exists, count := r.closed, r.mounts[name] != nil, len(r.mounts)
	r.mx.Unlock()
	switch {
	case closed:
		return RuntimeMount{}, errors.New("the VM is shutting down")
	case exists:
		return RuntimeMount{}, fmt.Errorf("%w: %s is mounted already", errRuntimeMountInvalid, name)
	case count >= seed.MaxRuntimeMounts:
		return RuntimeMount{}, fmt.Errorf("%w: at most %d mounts while the VM runs", errRuntimeMountInvalid, seed.MaxRuntimeMounts)
	}
	resolved, err := r.validate(source)
	if err != nil {
		return RuntimeMount{}, fmt.Errorf("%w: %w", errRuntimeMountInvalid, err)
	}

	supported, reason, err := r.guest.Hotplug(ctx)
	if err != nil {
		return RuntimeMount{}, fmt.Errorf("ask the VM's agent: %w", err)
	}
	if !supported {
		return RuntimeMount{}, fmt.Errorf("the VM cannot mount shares while it runs: %s", reason)
	}

	r.mx.Lock()
	r.next++
	n := r.next
	r.mx.Unlock()
	m := &runtimeMount{
		RuntimeMount: RuntimeMount{Name: name, Source: resolved, Target: filepath.Join(seed.RuntimeMountDir, name)},
		id:           seed.RuntimeMountTag(n),
		socket:       r.socket(n),
	}
	share := vmfs.Share{
		Tag: m.id, Socket: m.socket, Source: resolved, ReadOnly: true,
		GuestUID: r.guestUID, GuestGID: r.guestGID,
	}
	err = removeStale(m.socket)
	if err != nil {
		return RuntimeMount{}, err
	}
	m.server, err = r.startServer(share)
	if err != nil {
		return RuntimeMount{}, err
	}
	err = r.devices.AddFS(ctx, m.id, m.id, m.socket)
	if err != nil {
		// The request may have reached the hypervisor all the same (timeout, cancelled by
		// the user): the device is removed as well, which fails if it was never added. The
		// ID is this share's alone (never reused), so nothing else can be hit.
		r.takeDown(m, true)
		return RuntimeMount{}, fmt.Errorf("add the share to the VM: %w", err)
	}
	err = r.guest.MountShare(ctx, m.id, name)
	if err != nil {
		r.takeDown(m, true)
		return RuntimeMount{}, fmt.Errorf("mount in the VM: %w", err)
	}

	r.mx.Lock()
	if r.closed {
		r.mx.Unlock()
		r.takeDown(m, false) // The VM is gone or going.
		return RuntimeMount{}, errors.New("the VM is shutting down")
	}
	m.forwarding = closer.OneWay(r.forwarding)
	r.mounts[name] = m
	r.writeLocked()
	r.mx.Unlock()
	r.forward(m.forwarding, share)
	go r.watchEnd(m)
	r.logger.Info("runtime mount added", "name", name, "source", resolved, "id", m.id)
	return m.RuntimeMount, nil
}

// unmount takes the mount name down. The guest unmounts first; only its report of a mount
// in use stops it (unless force). Any other answer, or none, is logged and the host takes
// the share away anyway.
func (r *runtimeMounts) unmount(ctx context.Context, name string, force bool) error {
	r.opMx.Lock()
	defer r.opMx.Unlock()

	r.mx.Lock()
	m := r.mounts[name]
	r.mx.Unlock()
	if m == nil {
		return fmt.Errorf("%w: %s", errRuntimeMountUnknown, name)
	}

	err := r.guest.UnmountShare(ctx, name, force)
	if errors.Is(err, agentclient.ErrMountBusy) && !force {
		return ErrRuntimeMountBusy
	}
	if err != nil {
		r.logger.Warn("unmount in the VM failed, removing the share anyway", "name", name, "err", err)
	}

	r.mx.Lock()
	m.removing = true
	delete(r.mounts, name)
	r.writeLocked()
	r.mx.Unlock()
	r.takeDown(m, true)
	r.logger.Info("runtime mount removed", "name", name, "force", force)
	return nil
}

// takeDown removes the device (if added) and stops virtiofsd and the change forwarding.
// It never waits for the guest: a guest that does not release the device keeps a dead
// share, its ID stays taken until the VM stops (IDs are never reused).
func (r *runtimeMounts) takeDown(m *runtimeMount, removeDevice bool) {
	if removeDevice {
		ctx, cancel := context.WithTimeout(context.Background(), r.removeDeviceWait)
		err := r.devices.RemoveDevice(ctx, m.id)
		cancel()
		if err != nil {
			// Also after a failed add, where there usually is no device.
			r.logger.Warn("remove device", "id", m.id, "err", err)
		} else if m.server != nil {
			// The removal completes once the guest released the device; virtiofsd then ends
			// by itself. A guest that does not release it is not waited for longer.
			select {
			case <-m.server.exited:
			case <-time.After(r.releaseWait):
			}
		}
	}
	if m.forwarding != nil {
		_ = m.forwarding.Close() // Errors of the forwarder are logged by it.
	}
	if m.server != nil {
		m.server.stop(r.serverStopWait)
	}
	// virtiofsd may leave its socket and always leaves its PID file; best effort.
	_ = os.Remove(m.socket)
	_ = os.Remove(m.socket + ".pid")
}

// watchEnd takes a mount down whose virtiofsd ended while the VM runs: the guest ejected the
// device (guest root can) or virtiofsd failed. Not when the VM ends: its vhost-user
// disconnect ends virtiofsd as well (see Daemon.watch).
func (r *runtimeMounts) watchEnd(m *runtimeMount) {
	select {
	case <-m.server.exited:
	case <-r.closing:
		return
	}
	select {
	case <-r.vmmExited:
		return
	case <-r.closing:
		return
	case <-time.After(r.exitGrace):
	}
	r.mx.Lock()
	if m.removing || r.closed {
		r.mx.Unlock()
		return
	}
	m.removing = true
	delete(r.mounts, m.Name)
	r.writeLocked()
	r.ended = append(r.ended, m.Name)
	text := fmt.Sprintf("%d mount(s) of 'kastl mount' ended while the VM ran (removed in the VM or virtiofsd ended): %s",
		len(r.ended), strings.Join(r.ended, ", "))
	r.mx.Unlock()

	r.logger.Warn("runtime mount ended", "name", m.Name, "id", m.id)
	r.warn(runtimeEndedWarningKey, text)
	r.takeDown(m, true)
}

// close stops all runtime mounts once the VM is gone and removes the list.
func (r *runtimeMounts) close() {
	r.mx.Lock()
	r.closed = true
	mounts := slices.Collect(maps.Values(r.mounts))
	for _, m := range mounts {
		m.removing = true
	}
	r.mounts = map[string]*runtimeMount{}
	r.mx.Unlock()

	var wg sync.WaitGroup
	for _, m := range mounts {
		wg.Go(func() {
			r.takeDown(m, false) // The VM is gone.
		})
	}
	wg.Wait()
	_ = os.Remove(r.file) // Read only while the daemon runs.
}

// writeLocked writes the list for kastl status and kastl ui; mx must be held.
func (r *runtimeMounts) writeLocked() {
	err := state.WriteJSON(r.file, r.listLocked())
	if err != nil {
		r.logger.Warn("write runtime mounts", "err", err)
	}
}

// ReadRuntimeMounts returns the shares added while the VM runs, as the running daemon lists
// them in path (none if the file is missing).
func ReadRuntimeMounts(path string) ([]RuntimeMount, error) {
	var mounts []RuntimeMount
	err := state.ReadJSON(path, &mounts)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return mounts, err
}

// startRuntimeMounts sets up the shares added while the VM runs and serves the control API
// for them. forwarding is the parent of their change forwarding, agent the guest's agent.
func (d *Daemon) startRuntimeMounts(h closer.H, forwarding closer.Closer, agent *agentclient.Client) error {
	spec := d.spec
	err := os.Remove(spec.RuntimeMountsFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale runtime mounts: %w", err)
	}
	// Leftovers of a daemon that did not end cleanly.
	stale, err := filepath.Glob(filepath.Join(filepath.Dir(spec.ControlSocket), "runtime*.sock*"))
	if err != nil {
		return fmt.Errorf("find stale runtime mount sockets: %w", err)
	}
	for _, path := range stale {
		err = os.Remove(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stale %s: %w", path, err)
		}
	}
	var writable []string
	for _, share := range spec.Shares {
		if !share.ReadOnly {
			writable = append(writable, share.Source)
		}
	}
	socketDir := filepath.Dir(spec.ControlSocket)
	mounts := &runtimeMounts{
		mounts:  map[string]*runtimeMount{},
		logger:  d.logger.With("component", "runtime-mounts"),
		devices: vm.NewClient(spec.VM.APISocket),
		guest:   agent,
		validate: func(source string) (string, error) {
			return config.RuntimeMountSource(spec.Workspace, source, spec.KastlDirs, writable)
		},
		startServer: d.startVirtiofsd,
		forward: func(cl closer.Closer, share vmfs.Share) {
			d.forwardChanges(cl, cl, share, nil, agent)
		},
		forwarding:       forwarding,
		socket:           func(n int) string { return state.Paths{Runtime: socketDir}.RuntimeMountSocket(n) },
		file:             spec.RuntimeMountsFile,
		guestUID:         spec.GuestUID,
		guestGID:         spec.GuestGID,
		warn:             d.warnings.set,
		serverStopWait:   helperStopTimeout,
		removeDeviceWait: runtimeCleanupTimeout,
		releaseWait:      runtimeReleaseTimeout,
		closing:          d.ClosingChan(),
		vmmExited:        d.chExited,
		exitGrace:        helperExitGrace,
	}
	// After the VM is gone (closing hooks, among them the shutdown, run before).
	h.OnClose(mounts.close)
	return d.serveControl(h, mounts)
}
