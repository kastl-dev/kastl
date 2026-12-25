package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/desertbit/closer/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/agentclient"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/vmfs"
)

// fakeDevices records the hypervisor calls. A removal releases the device like a guest with
// hot-plug (ends its virtiofsd) unless stuck is set.
type fakeDevices struct {
	mx      sync.Mutex
	calls   []string
	addErr  error
	stuck   bool
	servers map[string]*helper
}

func (f *fakeDevices) AddFS(_ context.Context, id, tag, socket string) error {
	f.mx.Lock()
	defer f.mx.Unlock()
	f.calls = append(f.calls, "add "+id+" "+tag+" "+filepath.Base(socket))
	return f.addErr
}

func (f *fakeDevices) RemoveDevice(_ context.Context, id string) error {
	f.mx.Lock()
	defer f.mx.Unlock()
	f.calls = append(f.calls, "remove "+id)
	if server := f.servers[id]; server != nil && !f.stuck {
		_ = server.cmd.Process.Kill() // The guest released it: virtiofsd ends.
	}
	return nil
}

func (f *fakeDevices) log() []string {
	f.mx.Lock()
	defer f.mx.Unlock()
	return append([]string(nil), f.calls...)
}

// fakeGuest answers like an agent.
type fakeGuest struct {
	mx          sync.Mutex
	supported   bool
	reason      string
	hotplugErr  error
	mountErr    error
	unmountErr  error
	mounted     []string
	unmountedBy []string
}

func (f *fakeGuest) Hotplug(context.Context) (bool, string, error) {
	return f.supported, f.reason, f.hotplugErr
}

func (f *fakeGuest) MountShare(_ context.Context, tag, name string) error {
	f.mx.Lock()
	defer f.mx.Unlock()
	f.mounted = append(f.mounted, tag+" "+name)
	return f.mountErr
}

func (f *fakeGuest) UnmountShare(_ context.Context, name string, force bool) error {
	f.mx.Lock()
	defer f.mx.Unlock()
	f.unmountedBy = append(f.unmountedBy, fmt.Sprintf("%s force=%v", name, force))
	return f.unmountErr
}

type runtimeFixture struct {
	r          *runtimeMounts
	devices    *fakeDevices
	guest      *fakeGuest
	dir        string
	closing    chan struct{}
	vmmExited  chan struct{}
	mx         sync.Mutex
	warnings   map[string]string
	forwarders []closer.Closer
	started    []vmfs.Share
}

func newRuntimeFixture(t *testing.T) *runtimeFixture {
	t.Helper()
	dir := t.TempDir()
	f := &runtimeFixture{
		devices:   &fakeDevices{servers: map[string]*helper{}},
		guest:     &fakeGuest{supported: true},
		dir:       dir,
		closing:   make(chan struct{}),
		vmmExited: make(chan struct{}),
		warnings:  map[string]string{},
	}
	forwarding := closer.New()
	t.Cleanup(func() { _ = forwarding.Close() })
	f.r = &runtimeMounts{
		mounts:  map[string]*runtimeMount{},
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		devices: f.devices,
		guest:   f.guest,
		validate: func(source string) (string, error) {
			if strings.Contains(source, "bad") {
				return "", errors.New("source refused")
			}
			return source, nil
		},
		startServer: func(share vmfs.Share) (*helper, error) {
			// A socket and PID file like virtiofsd leaves them.
			require.NoError(t, os.WriteFile(share.Socket, nil, 0o600))
			require.NoError(t, os.WriteFile(share.Socket+".pid", nil, 0o600))
			server, err := startHelper(exec.Command("sleep", "60"))
			if err != nil {
				return nil, err
			}
			t.Cleanup(func() { server.stop(time.Second) })
			f.mx.Lock()
			f.started = append(f.started, share)
			f.mx.Unlock()
			f.devices.mx.Lock()
			f.devices.servers[share.Tag] = server
			f.devices.mx.Unlock()
			return server, nil
		},
		forward: func(cl closer.Closer, _ vmfs.Share) {
			f.mx.Lock()
			defer f.mx.Unlock()
			f.forwarders = append(f.forwarders, cl)
		},
		forwarding: forwarding,
		socket:     func(n int) string { return filepath.Join(dir, fmt.Sprintf("runtime%d.sock", n)) },
		file:       filepath.Join(dir, "mounts.json"),
		guestUID:   1000,
		guestGID:   1000,
		warn: func(key, text string) {
			f.mx.Lock()
			defer f.mx.Unlock()
			f.warnings[key] = text
		},
		serverStopWait:   time.Second,
		removeDeviceWait: time.Second,
		releaseWait:      time.Second,
		closing:          f.closing,
		vmmExited:        f.vmmExited,
		exitGrace:        50 * time.Millisecond,
	}
	return f
}

func (f *runtimeFixture) server(id string) *helper {
	f.devices.mx.Lock()
	defer f.devices.mx.Unlock()
	return f.devices.servers[id]
}

func exited(h *helper) bool {
	select {
	case <-h.exited:
		return true
	case <-time.After(2 * time.Second):
		return false
	}
}

func TestRuntimeMountAndUnmount(t *testing.T) {
	f := newRuntimeFixture(t)
	ctx := context.Background()

	m, err := f.r.mount(ctx, "/refs/docs", "docs")
	require.NoError(t, err)
	assert.Equal(t, RuntimeMount{Name: "docs", Source: "/refs/docs", Target: "/mnt/host/docs"}, m)
	assert.Equal(t, []string{"add kastl-rt1 kastl-rt1 runtime1.sock"}, f.devices.log())
	assert.Equal(t, []string{"kastl-rt1 docs"}, f.guest.mounted)
	require.Len(t, f.started, 1)
	assert.True(t, f.started[0].ReadOnly, "runtime mounts are read-only")
	assert.Equal(t, 1000, f.started[0].GuestUID)
	listed, err := ReadRuntimeMounts(f.r.file)
	require.NoError(t, err)
	assert.Equal(t, []RuntimeMount{m}, listed)

	require.NoError(t, f.r.unmount(ctx, "docs", false))
	assert.Equal(t, []string{"docs force=false"}, f.guest.unmountedBy)
	assert.Equal(t, []string{"add kastl-rt1 kastl-rt1 runtime1.sock", "remove kastl-rt1"}, f.devices.log())
	assert.True(t, exited(f.server("kastl-rt1")))
	assert.True(t, f.forwarders[0].IsClosed(), "change forwarding stopped")
	assert.NoFileExists(t, filepath.Join(f.dir, "runtime1.sock"))
	assert.NoFileExists(t, filepath.Join(f.dir, "runtime1.sock.pid"))
	listed, err = ReadRuntimeMounts(f.r.file)
	require.NoError(t, err)
	assert.Empty(t, listed)
	assert.Empty(t, f.warnings, "a removal by the host is no news")

	// IDs are never reused, not even for the same name.
	_, err = f.r.mount(ctx, "/refs/docs", "docs")
	require.NoError(t, err)
	assert.Contains(t, f.devices.log(), "add kastl-rt2 kastl-rt2 runtime2.sock")
}

func TestRuntimeMountRefused(t *testing.T) {
	ctx := context.Background()
	f := newRuntimeFixture(t)

	_, err := f.r.mount(ctx, "/refs", "Bad Name")
	assert.ErrorIs(t, err, errRuntimeMountInvalid)
	_, err = f.r.mount(ctx, "/bad", "x")
	assert.ErrorContains(t, err, "source refused")
	assert.ErrorIs(t, err, errRuntimeMountInvalid)

	for i := range seed.MaxRuntimeMounts {
		_, err = f.r.mount(ctx, "/refs", fmt.Sprintf("m%d", i))
		require.NoError(t, err)
	}
	_, err = f.r.mount(ctx, "/refs", "one-more")
	assert.ErrorContains(t, err, "at most 8")
	_, err = f.r.mount(ctx, "/refs", "m0")
	assert.ErrorContains(t, err, "mounted already")

	f.r.close()
	_, err = f.r.mount(ctx, "/refs", "late")
	assert.ErrorContains(t, err, "shutting down")
	assert.NoFileExists(t, f.r.file)
}

// TestRuntimeMountCleanupWithoutGuest covers every failure after a step that changed
// something: the daemon undoes it on its own, whatever the guest answers.
func TestRuntimeMountCleanupWithoutGuest(t *testing.T) {
	ctx := context.Background()

	t.Run("no hot-plug", func(t *testing.T) {
		f := newRuntimeFixture(t)
		f.guest.supported, f.guest.reason = false, "the guest kernel has no PCI hot-plug"
		_, err := f.r.mount(ctx, "/refs", "x")
		assert.ErrorContains(t, err, "cannot mount shares while it runs: the guest kernel has no PCI hot-plug")
		assert.Empty(t, f.started, "nothing started")
		assert.Empty(t, f.devices.log())
	})

	t.Run("agent does not answer", func(t *testing.T) {
		f := newRuntimeFixture(t)
		f.guest.hotplugErr = context.DeadlineExceeded
		_, err := f.r.mount(ctx, "/refs", "x")
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Empty(t, f.started)
	})

	t.Run("hypervisor refuses", func(t *testing.T) {
		f := newRuntimeFixture(t)
		f.devices.addErr = errors.New("409 not unique")
		_, err := f.r.mount(ctx, "/refs", "x")
		assert.ErrorContains(t, err, "add the share to the VM")
		assert.True(t, exited(f.server("kastl-rt1")), "virtiofsd stopped")
		// The add may have gone through all the same (timeout): removed in any case.
		assert.Equal(t, []string{"add kastl-rt1 kastl-rt1 runtime1.sock", "remove kastl-rt1"}, f.devices.log())
		assert.NoFileExists(t, filepath.Join(f.dir, "runtime1.sock"))
	})

	t.Run("mount in the guest fails", func(t *testing.T) {
		f := newRuntimeFixture(t)
		f.guest.mountErr = errors.New("did not appear")
		// A guest without hot-plug that claimed otherwise: it never releases the device.
		f.devices.stuck = true
		_, err := f.r.mount(ctx, "/refs", "x")
		assert.ErrorContains(t, err, "mount in the VM: did not appear")
		assert.Equal(t, []string{"add kastl-rt1 kastl-rt1 runtime1.sock", "remove kastl-rt1"}, f.devices.log())
		assert.True(t, exited(f.server("kastl-rt1")), "virtiofsd killed without waiting for the guest")
		assert.Empty(t, f.r.list())

		// The stuck ID stays taken; the next mount gets a new one.
		f.guest.mountErr = nil
		_, err = f.r.mount(ctx, "/refs", "x")
		require.NoError(t, err)
		assert.Contains(t, f.devices.log(), "add kastl-rt2 kastl-rt2 runtime2.sock")
	})

	t.Run("unmount: guest unreachable", func(t *testing.T) {
		f := newRuntimeFixture(t)
		_, err := f.r.mount(ctx, "/refs", "x")
		require.NoError(t, err)
		f.guest.unmountErr = errors.New("agent DELETE: timeout")
		require.NoError(t, f.r.unmount(ctx, "x", false))
		assert.Contains(t, f.devices.log(), "remove kastl-rt1")
		assert.True(t, exited(f.server("kastl-rt1")))
		assert.Empty(t, f.r.list())
	})

	t.Run("unmount: busy is advisory", func(t *testing.T) {
		f := newRuntimeFixture(t)
		_, err := f.r.mount(ctx, "/refs", "x")
		require.NoError(t, err)
		f.guest.unmountErr = agentclient.ErrMountBusy
		assert.ErrorIs(t, f.r.unmount(ctx, "x", false), ErrRuntimeMountBusy)
		assert.Len(t, f.r.list(), 1, "kept")
		// --force: the host takes it away whatever the guest says.
		require.NoError(t, f.r.unmount(ctx, "x", true))
		assert.Empty(t, f.r.list())
		assert.True(t, exited(f.server("kastl-rt1")))
	})

	t.Run("unknown", func(t *testing.T) {
		f := newRuntimeFixture(t)
		assert.ErrorIs(t, f.r.unmount(ctx, "x", false), errRuntimeMountUnknown)
	})
}

func TestRuntimeMountEjectedByGuest(t *testing.T) {
	f := newRuntimeFixture(t)
	ctx := context.Background()
	_, err := f.r.mount(ctx, "/refs", "a")
	require.NoError(t, err)
	_, err = f.r.mount(ctx, "/refs", "b")
	require.NoError(t, err)

	// Guest root ejects the device: virtiofsd ends.
	require.NoError(t, f.server("kastl-rt1").cmd.Process.Kill())
	// The forwarding is closed last, after the list, the warning and the device.
	require.Eventually(t, f.forwarders[0].IsClosed, 5*time.Second, 10*time.Millisecond)
	require.Len(t, f.r.list(), 1)
	assert.Equal(t, "b", f.r.list()[0].Name)
	assert.Contains(t, f.devices.log(), "remove kastl-rt1", "the host removes the device itself")
	f.mx.Lock()
	assert.Equal(t, "1 mount(s) of 'kastl mount' ended while the VM ran (removed in the VM or virtiofsd ended): a",
		f.warnings[runtimeEndedWarningKey])
	f.mx.Unlock()

	// When the VM ends, virtiofsd ends as well: that is no news.
	close(f.vmmExited)
	require.NoError(t, f.server("kastl-rt2").cmd.Process.Kill())
	time.Sleep(200 * time.Millisecond)
	assert.Len(t, f.r.list(), 1)
	f.r.close()
	assert.NotContains(t, f.warnings[runtimeEndedWarningKey], "b")
	assert.NoFileExists(t, f.r.file)
}

func TestControlHandler(t *testing.T) {
	f := newRuntimeFixture(t)
	cl := closer.New()
	t.Cleanup(func() { _ = cl.Close() })
	server := httptest.NewServer(controlHandler(cl, f.r))
	t.Cleanup(server.Close)
	client := &ControlClient{http: server.Client()}
	// The client dials the socket; here the test server's address.
	client.http.Transport = rewriteTransport{base: server.URL}

	ctx := context.Background()
	m, err := client.Mount(ctx, "/refs", "docs")
	require.NoError(t, err)
	assert.Equal(t, "/mnt/host/docs", m.Target)
	mounts, err := client.List(ctx)
	require.NoError(t, err)
	assert.Equal(t, []RuntimeMount{m}, mounts)

	_, err = client.Mount(ctx, "/bad", "x")
	assert.ErrorContains(t, err, "source refused")
	f.guest.unmountErr = agentclient.ErrMountBusy
	assert.ErrorIs(t, client.Unmount(ctx, "docs", false), ErrRuntimeMountBusy)
	require.NoError(t, client.Unmount(ctx, "docs", true))
	assert.ErrorContains(t, client.Unmount(ctx, "docs", false), "no such mount")
}

// rewriteTransport sends the client's requests to the test server.
type rewriteTransport struct{ base string }

func (r rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	target, err := http.NewRequestWithContext(req.Context(), req.Method, r.base+req.URL.RequestURI(), req.Body)
	if err != nil {
		return nil, err
	}
	out.URL, out.Host = target.URL, target.Host
	return http.DefaultTransport.RoundTrip(out)
}

func TestControlClientWithoutSocket(t *testing.T) {
	client := NewControlClient(filepath.Join(t.TempDir(), "control.sock"))
	_, err := client.List(context.Background())
	assert.ErrorIs(t, err, ErrNoControlSocket)
}
