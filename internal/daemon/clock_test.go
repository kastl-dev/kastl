package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestClockJumped(t *testing.T) {
	tests := []struct {
		name      string
		monotonic time.Duration
		wall      time.Duration
		want      bool
	}{
		{name: "no jump", monotonic: 5 * time.Second, wall: 5 * time.Second, want: false},
		{name: "small drift", monotonic: 5 * time.Second, wall: 6 * time.Second, want: false},
		{name: "exactly threshold", monotonic: 5 * time.Second, wall: 7 * time.Second, want: false},
		{name: "host suspended", monotonic: 5 * time.Second, wall: 10 * time.Minute, want: true},
		{name: "clock set back", monotonic: 5 * time.Second, wall: -time.Second, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, clockJumped(tt.monotonic, tt.wall, clockJumpThreshold))
		})
	}
}

// fakeSetter records SetTime calls and fails the first failures calls.
type fakeSetter struct {
	mx       sync.Mutex
	failures int
	calls    int
	called   chan struct{}
}

func (f *fakeSetter) SetTime(_ context.Context, _ time.Time) error {
	f.mx.Lock()
	defer f.mx.Unlock()
	f.calls++
	select {
	case f.called <- struct{}{}:
	default:
	}
	if f.calls <= f.failures {
		return errors.New("agent not ready")
	}
	return nil
}

func (f *fakeSetter) count() int {
	f.mx.Lock()
	defer f.mx.Unlock()
	return f.calls
}

func TestClockSyncRun(t *testing.T) {
	tests := []struct {
		name      string
		failures  int
		wantCalls int
	}{
		{name: "syncs immediately and periodically", failures: 0, wantCalls: 3},
		{name: "retries until the agent answers", failures: 2, wantCalls: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setter := &fakeSetter{failures: tt.failures, called: make(chan struct{}, 100)}
			syncer := newClockSync(setter, slog.New(slog.NewTextHandler(io.Discard, nil)))
			syncer.syncInterval = 30 * time.Millisecond
			syncer.retryInterval = 10 * time.Millisecond
			syncer.checkInterval = 10 * time.Millisecond

			closingChan := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- syncer.run(closingChan)
			}()

			assert.Eventually(t, func() bool {
				return setter.count() >= tt.wantCalls
			}, 2*time.Second, 5*time.Millisecond)

			close(closingChan)
			select {
			case err := <-done:
				assert.NoError(t, err)
			case <-time.After(time.Second):
				t.Fatal("clock sync did not stop on closing")
			}
		})
	}
}

func TestClockSyncStopsWhileRequestHangs(t *testing.T) {
	setter := &blockingSetter{entered: make(chan struct{})}
	syncer := newClockSync(setter, slog.New(slog.NewTextHandler(io.Discard, nil)))

	closingChan := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- syncer.run(closingChan)
	}()

	<-setter.entered
	close(closingChan)
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("clock sync did not abort the hanging request on closing")
	}
}

// blockingSetter blocks until the request context is done.
type blockingSetter struct {
	entered chan struct{}
	once    sync.Once
}

func (b *blockingSetter) SetTime(ctx context.Context, _ time.Time) error {
	b.once.Do(func() {
		close(b.entered)
	})
	<-ctx.Done()
	return ctx.Err()
}
