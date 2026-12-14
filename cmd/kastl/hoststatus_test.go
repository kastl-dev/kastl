package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeStatus counts reads and answers with the next result; block holds reads until closed.
type fakeStatus struct {
	mu     sync.Mutex
	reads  int
	result int
	err    error
	block  chan struct{}
}

func (f *fakeStatus) count(ctx context.Context, _ string) (int, error) {
	f.mu.Lock()
	f.reads++
	block, result, err := f.block, f.result, f.err
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return result, err
}

func (f *fakeStatus) set(result int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.result, f.err = result, err
}

func (f *fakeStatus) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// newTestHostStatusCache returns a cache reading from status with a settable clock.
func newTestHostStatusCache(status *fakeStatus, now *time.Time) *hostStatusCache {
	c := newHostStatusCache()
	c.count = status.count
	c.now = func() time.Time { return *now }
	return c
}

func TestHostStatusCacheMaxAge(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1000, 0)
	status := &fakeStatus{result: 3}
	c := newTestHostStatusCache(status, &now)

	assert.Equal(t, 3, c.Uncommitted(ctx, "/p", time.Minute))
	status.set(5, nil)

	// Within maxAge: cached, no new read.
	now = now.Add(30 * time.Second)
	assert.Equal(t, 3, c.Uncommitted(ctx, "/p", time.Minute))
	assert.Equal(t, 1, status.readCount())

	// A shorter maxAge (the VM got selected) reads again.
	assert.Equal(t, 5, c.Uncommitted(ctx, "/p", 2*time.Second))
	assert.Equal(t, 2, status.readCount())

	// Working trees are cached separately.
	assert.Equal(t, 5, c.Uncommitted(ctx, "/other", time.Minute))
	assert.Equal(t, 3, status.readCount())
}

func TestHostStatusCacheErrorIsUnknown(t *testing.T) {
	now := time.Unix(1000, 0)
	status := &fakeStatus{result: 2}
	c := newTestHostStatusCache(status, &now)
	require.Equal(t, 2, c.Uncommitted(context.Background(), "/p", 0))

	status.set(0, errors.New("not a git repository"))
	assert.Equal(t, -1, c.Uncommitted(context.Background(), "/p", 0))
}

func TestHostStatusCacheSlowRead(t *testing.T) {
	now := time.Unix(1000, 0)
	status := &fakeStatus{result: 4}
	c := newTestHostStatusCache(status, &now)
	require.Equal(t, 4, c.Uncommitted(context.Background(), "/p", 0))

	// A slow read: callers whose context ends get the last count, and no second read
	// starts while it runs.
	status.mu.Lock()
	status.block = make(chan struct{})
	status.result = 7
	block := status.block
	status.mu.Unlock()
	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		assert.Equal(t, 4, c.Uncommitted(ctx, "/p", 0))
		cancel()
	}
	assert.Equal(t, 2, status.readCount())

	// Once it finished, its result is there.
	close(block)
	assert.Equal(t, 7, c.Uncommitted(context.Background(), "/p", time.Hour))
	assert.Equal(t, 2, status.readCount())
}

func TestHostStatusCacheUnknownWhileFirstReadRuns(t *testing.T) {
	now := time.Unix(1000, 0)
	status := &fakeStatus{result: 1, block: make(chan struct{})}
	c := newTestHostStatusCache(status, &now)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	assert.Equal(t, -1, c.Uncommitted(ctx, "/p", 0))
	close(status.block)
}

func TestHostStatusCacheForgetsUnusedWorkingTrees(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1000, 0)
	status := &fakeStatus{result: 1}
	c := newTestHostStatusCache(status, &now)
	c.Uncommitted(ctx, "/gone", time.Hour)

	now = now.Add(hostStatusForget)
	c.Uncommitted(ctx, "/p", time.Hour)
	c.mu.Lock()
	defer c.mu.Unlock()
	assert.NotContains(t, c.entries, "/gone")
	assert.Contains(t, c.entries, "/p")
}

func TestHostStatusCacheSpacesSlowReads(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1000, 0)
	reads := 0
	c := newHostStatusCache()
	c.now = func() time.Time { return now }
	// Each read takes 3 s on the cache's clock (it runs while the caller waits, so the
	// clock is not read concurrently).
	c.count = func(context.Context, string) (int, error) {
		reads++
		now = now.Add(3 * time.Second)
		return 1, nil
	}

	// A single slow read does not space the next one.
	require.Equal(t, 1, c.Uncommitted(ctx, "/p", 2*time.Second))
	now = now.Add(2 * time.Second)
	c.Uncommitted(ctx, "/p", 2*time.Second)
	assert.Equal(t, 2, reads)

	// Two slow reads in a row: the tree rests 9 × 3 s after the second, next start ≥ 30 s.
	now = now.Add(20 * time.Second) // 23 s after the start.
	c.Uncommitted(ctx, "/p", 2*time.Second)
	assert.Equal(t, 2, reads)
	now = now.Add(7 * time.Second) // 30 s after the start.
	c.Uncommitted(ctx, "/p", 2*time.Second)
	assert.Equal(t, 3, reads)
}

func TestHostStatusCacheRetriesAfterSingleTimeout(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1000, 0)
	reads := 0
	c := newHostStatusCache()
	c.now = func() time.Time { return now }
	c.count = func(context.Context, string) (int, error) {
		reads++
		if reads == 1 {
			now = now.Add(hostStatusTimeout) // The first read runs into the timeout.
			return 0, context.DeadlineExceeded
		}
		now = now.Add(100 * time.Millisecond)
		return 4, nil
	}

	assert.Equal(t, -1, c.Uncommitted(ctx, "/p", 2*time.Second))
	now = now.Add(2 * time.Second)
	assert.Equal(t, 4, c.Uncommitted(ctx, "/p", 2*time.Second))
	assert.Equal(t, 2, reads)
}
