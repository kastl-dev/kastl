package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/fswatch"
)

func TestFuseIocRemoteNotify(t *testing.T) {
	// _IOW(229, 0x80, struct fuse_remote_notify) with sizeof == 264, as in the kernel patch.
	assert.Equal(t, uint(0x4108e580), uint(fuseIocRemoteNotify))
}

// notifyCall is one recorded call of fakeNotifier.
type notifyCall struct {
	Dir    string
	Name   string
	Mask   uint32
	Cookie uint32
}

// fakeNotifier records calls and returns err.
type fakeNotifier struct {
	calls []notifyCall
	err   error
}

func (f *fakeNotifier) Notify(dir, name string, mask, cookie uint32) error {
	f.calls = append(f.calls, notifyCall{Dir: dir, Name: name, Mask: mask, Cookie: cookie})
	return f.err
}

// fakeClock is a settable time source.
type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	return c.now
}

func TestEchoFilter(t *testing.T) {
	var (
		clock  = &fakeClock{now: time.Unix(1000, 0)}
		filter = newEchoFilter(2*time.Second, clock.Now)
	)

	// A guest change makes the host's report of it an echo, until the window passes.
	filter.observe([]fswatch.Event{{Path: "local", Mask: unix.IN_CREATE}})
	assert.True(t, filter.isEcho("local"))
	assert.False(t, filter.isEcho("other"))

	clock.now = clock.now.Add(2 * time.Second)
	assert.False(t, filter.isEcho("local"))

	// A replayed host change seen by the guest watch is not the guest's own.
	filter.markInjected("host")
	filter.observe([]fswatch.Event{{Path: "host", Mask: unix.IN_CREATE}})
	assert.False(t, filter.isEcho("host"))

	// Rescans are never recorded.
	filter.observe([]fswatch.Event{{Path: "dir", Mask: fswatch.Rescan}})
	assert.False(t, filter.isEcho("dir"))
}

func TestEchoFilterPrunes(t *testing.T) {
	var (
		clock  = &fakeClock{now: time.Unix(1000, 0)}
		filter = newEchoFilter(time.Second, clock.Now)
	)
	events := make([]fswatch.Event, echoPruneThreshold+1)
	for i := range events {
		events[i] = fswatch.Event{Path: fmt.Sprintf("f%d", i), Mask: unix.IN_MODIFY}
	}
	filter.observe(events)

	clock.now = clock.now.Add(time.Second)
	filter.observe([]fswatch.Event{{Path: "new", Mask: unix.IN_MODIFY}})
	assert.Len(t, filter.local, 1)
}

func TestValidChangeEvent(t *testing.T) {
	tests := []struct {
		name string
		ev   fswatch.Event
		want bool
	}{
		{name: "file", ev: fswatch.Event{Path: "a/b", Mask: unix.IN_MODIFY}, want: true},
		{name: "directory", ev: fswatch.Event{Path: "a", Mask: unix.IN_CREATE | unix.IN_ISDIR}, want: true},
		{name: "root rescan", ev: fswatch.Event{Path: "", Mask: fswatch.Rescan}, want: true},
		{name: "directory rescan", ev: fswatch.Event{Path: "a/b", Mask: fswatch.Rescan}, want: true},
		{name: "empty path", ev: fswatch.Event{Path: "", Mask: unix.IN_MODIFY}, want: false},
		{name: "escaping path", ev: fswatch.Event{Path: "../a", Mask: unix.IN_MODIFY}, want: false},
		{name: "absolute path", ev: fswatch.Event{Path: "/etc/passwd", Mask: unix.IN_MODIFY}, want: false},
		{name: "unclean path", ev: fswatch.Event{Path: "a//b", Mask: unix.IN_MODIFY}, want: false},
		{name: "escaping rescan", ev: fswatch.Event{Path: "..", Mask: fswatch.Rescan}, want: false},
		{name: "no event", ev: fswatch.Event{Path: "a", Mask: unix.IN_ISDIR}, want: false},
		{name: "unsupported event", ev: fswatch.Event{Path: "a", Mask: unix.IN_OPEN}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, validChangeEvent(tt.ev))
		})
	}
}

// newTestChanges returns hostChanges with a single share "tag" using notifier.
func newTestChanges(notifier changeNotifier, echoes *echoFilter) (*hostChanges, *changeShare) {
	share := &changeShare{notifier: notifier, echoes: echoes}
	return &hostChanges{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		shares: map[string]*changeShare{"tag": share},
	}, share
}

func TestHostChangesApply(t *testing.T) {
	var (
		clock    = &fakeClock{now: time.Unix(1000, 0)}
		echoes   = newEchoFilter(time.Second, clock.Now)
		notifier = &fakeNotifier{}
	)
	changes, share := newTestChanges(notifier, echoes)
	echoes.observe([]fswatch.Event{{Path: "mine", Mask: unix.IN_CREATE}})

	err := changes.apply(share, []fswatch.Event{
		{Path: "dir/a", Mask: unix.IN_MOVED_TO, Cookie: 7},
		{Path: "mine", Mask: unix.IN_CREATE}, // Echo of the guest's own change.
		{Path: "", Mask: fswatch.Rescan},
		{Path: "dir/sub", Mask: fswatch.Rescan},
	})
	require.NoError(t, err)

	assert.Equal(t, []notifyCall{
		{Dir: "dir", Name: "a", Mask: unix.IN_MOVED_TO, Cookie: 7},
		{Dir: "", Name: "", Mask: unix.IN_ATTRIB},
		{Dir: "dir/sub", Name: "", Mask: unix.IN_ATTRIB},
	}, notifier.calls)
	assert.False(t, echoes.isEcho("dir/a"), "replayed changes are no guest changes")

	// The guest watch reports the replayed events back; they must not become echoes.
	echoes.observe([]fswatch.Event{
		{Path: "dir/a", Mask: unix.IN_MOVED_TO, Cookie: 7},
		{Path: "dir/sub", Mask: unix.IN_ATTRIB | unix.IN_ISDIR},
	})
	assert.False(t, echoes.isEcho("dir/a"))
	assert.False(t, echoes.isEcho("dir/sub"), "a rescan is no guest change")
}

func TestHostChangesHandler(t *testing.T) {
	valid := changesRequest{Tag: "tag", Events: []fswatch.Event{{Path: "a", Mask: unix.IN_CREATE}}}

	tests := []struct {
		name        string
		body        any
		notifyErr   error
		unsupported bool
		wantStatus  int
		wantCalls   int
	}{
		{name: "applied", body: valid, wantStatus: http.StatusNoContent, wantCalls: 1},
		{
			name:       "other errors are skipped",
			body:       valid,
			notifyErr:  unix.EIO,
			wantStatus: http.StatusNoContent,
			wantCalls:  1,
		},
		{name: "unknown share", body: changesRequest{Tag: "other"}, wantStatus: http.StatusNotFound},
		{name: "invalid json", body: "{", wantStatus: http.StatusBadRequest},
		{
			name:       "invalid event",
			body:       changesRequest{Tag: "tag", Events: []fswatch.Event{{Path: "../x", Mask: unix.IN_CREATE}}},
			wantStatus: http.StatusBadRequest,
		},
		{name: "unsupported kernel", body: valid, unsupported: true, wantStatus: http.StatusNotImplemented},
		{
			name:       "kernel turns out unsupported",
			body:       valid,
			notifyErr:  fmt.Errorf("%w: %w", errNotifyUnsupported, unix.ENOTTY),
			wantStatus: http.StatusNotImplemented,
			wantCalls:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notifier := &fakeNotifier{err: tt.notifyErr}
			changes, share := newTestChanges(notifier, nil)
			share.unsupported = tt.unsupported

			var body []byte
			if s, ok := tt.body.(string); ok {
				body = []byte(s)
			} else {
				var err error
				body, err = json.Marshal(tt.body)
				require.NoError(t, err)
			}

			rec := httptest.NewRecorder()
			changes.handler()(rec, httptest.NewRequest(http.MethodPost, "/v1/fs/changes", bytes.NewReader(body)))
			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Len(t, notifier.calls, tt.wantCalls)
		})
	}
}

func TestFuseNotifierChecksMountRoot(t *testing.T) {
	// "/" is the root of a mount wherever the test runs; a temporary directory is not.
	root, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	defer func() {
		_ = unix.Close(root) // O_PATH descriptor.
	}()
	id, err := mountIDOf(root)
	require.NoError(t, err)
	require.NoError(t, checkMountRoot(root, id))
	assert.ErrorIs(t, checkMountRoot(root, id+1), errNotMountRoot)

	fd, err := fuseNotifier{root: "/", mountID: id}.openDir("")
	require.NoError(t, err)
	_ = unix.Close(fd) // Read-only directory.

	// The mount point path leads somewhere else now (another mount, or a plain directory).
	_, err = fuseNotifier{root: "/", mountID: id + 1}.openDir("")
	assert.ErrorIs(t, err, errNotMountRoot)
	_, err = fuseNotifier{root: t.TempDir(), mountID: id}.openDir("")
	assert.ErrorIs(t, err, errNotMountRoot)
}
