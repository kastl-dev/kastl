package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/desertbit/closer/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/agentclient"
	"github.com/kastl-dev/kastl/internal/fswatch"
	"github.com/kastl-dev/kastl/internal/gitguard"
	"github.com/kastl-dev/kastl/internal/vmfs"
)

// fakeChangeSink records sent batches and returns the queued errors in order.
type fakeChangeSink struct {
	mx      sync.Mutex
	batches [][]fswatch.Event
	errs    []error
	sent    chan struct{}
}

func newFakeChangeSink(errs ...error) *fakeChangeSink {
	return &fakeChangeSink{errs: errs, sent: make(chan struct{}, 16)}
}

func (f *fakeChangeSink) send(_ context.Context, events []fswatch.Event) error {
	f.mx.Lock()
	defer f.mx.Unlock()
	f.batches = append(f.batches, events)
	var err error
	if len(f.errs) > 0 {
		err, f.errs = f.errs[0], f.errs[1:]
	}
	f.sent <- struct{}{}
	return err
}

func (f *fakeChangeSink) snapshot() [][]fswatch.Event {
	f.mx.Lock()
	defer f.mx.Unlock()
	return append([][]fswatch.Event(nil), f.batches...)
}

// waitSent waits for n sends.
func (f *fakeChangeSink) waitSent(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-f.sent:
		case <-time.After(5 * time.Second):
			require.FailNow(t, fmt.Sprintf("send %d of %d not called", i+1, n))
		}
	}
}

// testForwardTiming are short delays for the tests.
var testForwardTiming = forwardTiming{delay: 20 * time.Millisecond, backoffMin: 50 * time.Millisecond, backoffMax: 200 * time.Millisecond}

// startForwardLoop runs forwardLoop in the background and returns a function waiting for its end.
func startForwardLoop(ctx context.Context, queue *changeQueue, timing forwardTiming, sink *fakeChangeSink) (wait func(t *testing.T)) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		forwardLoop(ctx, queue, timing, sink.send, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	return func(t *testing.T) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "forward loop did not stop")
		}
	}
}

func TestForwardLoopBatchesAndCoalesces(t *testing.T) {
	var (
		ctx, cancel = context.WithCancel(context.Background())
		queue       = newChangeQueue()
		sink        = newFakeChangeSink()
		modify      = fswatch.Event{Path: "a", Mask: unix.IN_MODIFY}
		create      = fswatch.Event{Path: "b", Mask: unix.IN_CREATE}
	)
	defer cancel()

	// Both batches arrive within the delay and are sent together, the repetition once.
	queue.push([]fswatch.Event{modify, modify})
	queue.push([]fswatch.Event{create, modify})
	wait := startForwardLoop(ctx, queue, testForwardTiming, sink)

	sink.waitSent(t, 1)
	assert.Equal(t, [][]fswatch.Event{{create, modify}}, sink.snapshot())

	cancel()
	wait(t)
}

func TestForwardLoopKeepsGoingAfterErrors(t *testing.T) {
	var (
		ctx, cancel = context.WithCancel(context.Background())
		queue       = newChangeQueue()
		sink        = newFakeChangeSink(errors.New("guest not ready"), errors.New("still not ready"))
		first       = fswatch.Event{Path: "a", Mask: unix.IN_CREATE}
		second      = fswatch.Event{Path: "b", Mask: unix.IN_CREATE}
		third       = fswatch.Event{Path: "c", Mask: unix.IN_CREATE}
		timing      = forwardTiming{delay: time.Millisecond, backoffMin: 200 * time.Millisecond, backoffMax: 400 * time.Millisecond}
	)
	defer cancel()
	wait := startForwardLoop(ctx, queue, timing, sink)

	queue.push([]fswatch.Event{first})
	sink.waitSent(t, 1)
	start := time.Now()
	queue.push([]fswatch.Event{second})
	sink.waitSent(t, 1)
	assert.GreaterOrEqual(t, time.Since(start), timing.backoffMin, "the next send waits after a failure")
	start = time.Now()
	queue.push([]fswatch.Event{third})
	sink.waitSent(t, 1)
	assert.GreaterOrEqual(t, time.Since(start), 2*timing.backoffMin, "the backoff doubles")

	assert.Equal(t, [][]fswatch.Event{{first}, {second}, {third}}, sink.snapshot())
	cancel()
	wait(t)
}

func TestForwardLoopStops(t *testing.T) {
	tests := []struct {
		name string
		// stop ends the loop given its queue.
		stop func(queue *changeQueue)
	}{
		{
			name: "guest does not support changes",
			stop: func(queue *changeQueue) {
				queue.push([]fswatch.Event{{Path: "a", Mask: unix.IN_CREATE}})
			},
		},
		{
			name: "queue closed",
			stop: func(queue *changeQueue) {
				queue.close()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				queue = newChangeQueue()
				sink  = newFakeChangeSink(fmt.Errorf("wrapped: %w", agentclient.ErrChangesNotSupported))
			)
			wait := startForwardLoop(context.Background(), queue, testForwardTiming, sink)
			tt.stop(queue)
			wait(t)
		})
	}
}

func TestChangeQueue(t *testing.T) {
	tests := []struct {
		name string
		// act fills the queue.
		act  func(queue *changeQueue)
		want []fswatch.Event
		// bounded expects a root rescan and few events instead of want.
		bounded    bool
		wantClosed bool
	}{
		{
			name: "keeps order",
			act: func(queue *changeQueue) {
				queue.push([]fswatch.Event{{Path: "a", Mask: unix.IN_CREATE}})
				queue.push(nil)
				queue.push([]fswatch.Event{{Path: "b", Mask: unix.IN_CREATE}})
			},
			want: []fswatch.Event{{Path: "a", Mask: unix.IN_CREATE}, {Path: "b", Mask: unix.IN_CREATE}},
		},
		{
			name: "bounded without blocking",
			act: func(queue *changeQueue) {
				for i := range 100 * maxChangeEvents {
					queue.push([]fswatch.Event{{Path: fmt.Sprintf("d%d/f", i), Mask: unix.IN_CREATE}})
				}
			},
			bounded: true,
		},
		{
			name: "closed keeps pending",
			act: func(queue *changeQueue) {
				queue.push([]fswatch.Event{{Path: "a", Mask: unix.IN_CREATE}})
				queue.close()
				queue.push([]fswatch.Event{{Path: "b", Mask: unix.IN_CREATE}})
			},
			want:       []fswatch.Event{{Path: "a", Mask: unix.IN_CREATE}},
			wantClosed: true,
		},
		{
			name: "stopped drops",
			act: func(queue *changeQueue) {
				queue.push([]fswatch.Event{{Path: "a", Mask: unix.IN_CREATE}})
				queue.stop()
				queue.push([]fswatch.Event{{Path: "b", Mask: unix.IN_CREATE}})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			queue := newChangeQueue()
			tt.act(queue)
			pending, closed := queue.take()
			if tt.bounded {
				assert.Contains(t, pending, fswatch.Event{Path: "", Mask: fswatch.Rescan})
			} else {
				assert.Equal(t, tt.want, pending)
			}
			assert.Equal(t, tt.wantClosed, closed)
			assert.LessOrEqual(t, len(pending), 4*maxChangeEvents+1)
		})
	}
}

func TestGuardTargetsPermissionsAndNesting(t *testing.T) {
	tests := []struct {
		name   string
		events []fswatch.Event
		dirs   []string
		trees  []string
	}{
		{
			// The guest made a directory searchable again: what it hid is checked.
			name:   "permissions of a directory",
			events: []fswatch.Event{{Path: "p", Mask: unix.IN_ATTRIB | unix.IN_ISDIR}},
			trees:  []string{"p"},
		},
		{
			name:   "permissions of a file",
			events: []fswatch.Event{{Path: "p/f", Mask: unix.IN_ATTRIB}},
		},
		{
			name: "repeated",
			events: []fswatch.Event{
				{Path: "p", Mask: unix.IN_ATTRIB | unix.IN_ISDIR},
				{Path: "p", Mask: unix.IN_ATTRIB | unix.IN_ISDIR},
				{Path: "q", Mask: unix.IN_CREATE | unix.IN_ISDIR},
				{Path: "q", Mask: unix.IN_ATTRIB | unix.IN_ISDIR},
			},
			trees: []string{"p", "q"},
		},
		{
			name: "below another tree",
			events: []fswatch.Event{
				{Path: "a/b/c", Mask: unix.IN_ATTRIB | unix.IN_ISDIR},
				{Path: "a/b", Mask: unix.IN_CREATE | unix.IN_ISDIR},
				{Path: "a/bc", Mask: unix.IN_ATTRIB | unix.IN_ISDIR},
				{Path: "x/.git", Mask: unix.IN_CREATE | unix.IN_ISDIR},
			},
			dirs:  []string{"x"},
			trees: []string{"a/b", "a/bc"},
		},
		{
			name: "below a rescan of the root",
			events: []fswatch.Event{
				{Path: "a", Mask: unix.IN_ATTRIB | unix.IN_ISDIR},
				{Path: "", Mask: fswatch.Rescan},
			},
			trees: []string{""},
		},
		{
			name:   "inside a .git",
			events: []fswatch.Event{{Path: "x/.git/objects", Mask: unix.IN_ATTRIB | unix.IN_ISDIR}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dirs, trees := guardTargets(tt.events)
			assert.Equal(t, tt.dirs, dirs)
			assert.Equal(t, tt.trees, trees)
		})
	}
}

func TestGuardRepositoryBelowUnsearchableParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	source := t.TempDir()
	d := newWatchDaemon(t, filepath.Join(t.TempDir(), "warnings.json"))
	d.guardRescanInterval = time.Hour
	in := make(chan []fswatch.Event)
	queue, _ := startGuardLoop(t, d, source, in, func() bool { return false })

	// mkdir -p p/s/.git; chmod 600 p, before the guard handles the event of s.
	require.NoError(t, os.MkdirAll(filepath.Join(source, "p", "s", ".git"), 0o755))
	require.NoError(t, os.Chmod(filepath.Join(source, "p"), 0o600))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(source, "p"), 0o755) })
	in <- []fswatch.Event{{Path: "p/s", Mask: unix.IN_CREATE | unix.IN_ISDIR}}
	waitQueued(t, queue)
	assert.DirExists(t, filepath.Join(source, "p", "s", ".git.kastl-blocked"))

	// Hidden from the guard while p is not searchable, found when the guest restores it.
	require.NoError(t, os.MkdirAll(filepath.Join(source, "p", "t", ".git"), 0o755))
	require.NoError(t, os.Chmod(filepath.Join(source, "p"), 0o755))
	in <- []fswatch.Event{{Path: "p", Mask: unix.IN_ATTRIB | unix.IN_ISDIR}}
	waitQueued(t, queue)
	assert.DirExists(t, filepath.Join(source, "p", "t", ".git.kastl-blocked"))
}

func TestForwardChangesChecksShareWhenWatched(t *testing.T) {
	source := t.TempDir()
	// Created while the initial walk runs, in a directory not yet watched: no event.
	require.NoError(t, os.MkdirAll(filepath.Join(source, "early", "x", ".git"), 0o755))
	d := newWatchDaemon(t, "")
	d.guardRescanInterval = time.Hour
	guard, err := gitguard.Open(source)
	require.NoError(t, err)
	defer guard.Close()

	forwarding := closer.New()
	defer forwarding.Close()
	guarding := closer.New()
	defer guarding.Close()
	d.forwardChanges(forwarding, guarding, vmfs.Share{Source: source, Tag: "t"}, guard, &stallingReporter{})

	assert.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(source, "early", "x", ".git.kastl-blocked"))
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "checked once the watch is complete")
}

func TestForwardChangesStopsWithoutWatchWarning(t *testing.T) {
	for i := range 200 {
		source := t.TempDir()
		d := newWatchDaemon(t, filepath.Join(t.TempDir(), "warnings.json"))
		d.guardRescanInterval = time.Hour
		guard, err := gitguard.Open(source)
		require.NoError(t, err)

		forwarding := closer.New()
		guarding := closer.New()
		d.forwardChanges(forwarding, guarding, vmfs.Share{Source: source, Tag: "t"}, guard, &stallingReporter{})
		if i%2 == 1 {
			time.Sleep(10 * time.Millisecond) // Also after the initial walk.
		}
		require.NoError(t, guarding.Close())
		require.NoError(t, forwarding.Close())
		require.NoError(t, guard.Close())
		assert.Empty(t, d.warnings.list(), "stopping the guard is no watch failure")
	}
}

func TestDrainBatches(t *testing.T) {
	events := make(chan []fswatch.Event, 4)
	events <- []fswatch.Event{{Path: "b"}}
	events <- []fswatch.Event{{Path: "c"}, {Path: "d"}}

	merged, open := drainBatches([]fswatch.Event{{Path: "a"}}, events)
	assert.True(t, open)
	assert.Equal(t, []fswatch.Event{{Path: "a"}, {Path: "b"}, {Path: "c"}, {Path: "d"}}, merged)
	assert.Empty(t, events, "all waiting batches taken")

	// Nothing waiting: the batch as it is, without blocking.
	merged, open = drainBatches([]fswatch.Event{{Path: "a"}}, events)
	assert.True(t, open)
	assert.Len(t, merged, 1)

	// A closed channel ends the watch; what came before it is kept.
	events <- []fswatch.Event{{Path: "e"}}
	close(events)
	merged, open = drainBatches(nil, events)
	assert.False(t, open)
	assert.Equal(t, []fswatch.Event{{Path: "e"}}, merged)
}

func TestDrainBatchesBounded(t *testing.T) {
	events := make(chan []fswatch.Event, 3)
	full := make([]fswatch.Event, maxDrainedEvents)
	events <- full
	events <- []fswatch.Event{{Path: "later"}}

	merged, open := drainBatches(nil, events)
	assert.True(t, open)
	assert.Len(t, merged, maxDrainedEvents)
	assert.Len(t, events, 1, "the rest waits for the next round")
}
