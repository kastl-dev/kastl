package main

import (
	"context"
	"sync"
	"time"

	"github.com/kastl-dev/kastl/internal/gitsync"
)

const (
	// hostStatusMaxAgeSelected is the maximum age of the host working tree status of the
	// selected VM: read again on about every refresh, so a commit shows up at once unless
	// git status is persistently slow (hostStatusSpacing).
	hostStatusMaxAgeSelected = 2 * time.Second
	// hostStatusMaxAgeOther is the maximum age for the VMs that are not selected.
	hostStatusMaxAgeOther = 30 * time.Second
	// hostStatusWait bounds how long a scan waits for a read; a slower one shows its result
	// on a later scan.
	hostStatusWait = 300 * time.Millisecond
	// hostStatusTimeout bounds one read. It runs beyond the scan of a VM (infoTimeout of
	// the UI), so a large working tree is still counted, only a scan later.
	hostStatusTimeout = 20 * time.Second
	// hostStatusForget drops working trees not asked for this long (VM destroyed, project
	// moved).
	hostStatusForget = 10 * time.Minute
	// hostStatusSpacing is how many times as long as the last two reads took (the shorter
	// one) a working tree rests before the next one: a persistently slow git status must
	// not run back to back, while a single slow read (cold page cache, disk contention, a
	// timeout) does not hold back the next one.
	hostStatusSpacing = 9
)

// hostStatusCache counts the uncommitted files of host working trees for kastl ui. At most
// one read per working tree runs at a time, in the background: a caller waits for it only
// until its context ends and otherwise gets the last count, so a slow git status neither
// blocks the scan nor starts again on every refresh.
type hostStatusCache struct {
	// count reads the number of uncommitted files of the working tree dir.
	count func(ctx context.Context, dir string) (int, error)
	// now returns the current time (replaced in tests).
	now func() time.Time
	// timeout bounds one read.
	timeout time.Duration

	mu      sync.Mutex
	entries map[string]*hostStatusEntry
}

// hostStatusEntry is the cached status of one working tree.
type hostStatusEntry struct {
	// count is the number of uncommitted files, -1 if unknown (not read yet or failed).
	count int
	// readAt is when the read that produced count started, zero if none finished.
	readAt time.Time
	// took is how long that read took, failed or not.
	took time.Duration
	// previousTook is how long the read before it took, zero if none.
	previousTook time.Duration
	// usedAt is when the entry was last asked for.
	usedAt time.Time
	// done is closed when the running read finished; nil while none runs.
	done chan struct{}
}

// newHostStatusCache returns a cache that reads with git status.
func newHostStatusCache() *hostStatusCache {
	return &hostStatusCache{
		count: func(ctx context.Context, dir string) (int, error) {
			return gitsync.Repo{Dir: dir}.UncommittedFiles(ctx)
		},
		now:     time.Now,
		timeout: hostStatusTimeout,
		entries: make(map[string]*hostStatusEntry),
	}
}

// Uncommitted returns the number of uncommitted files in the working tree dir, at most
// maxAge old if the read finishes before ctx ends, else the last count; -1 if unknown.
func (c *hostStatusCache) Uncommitted(ctx context.Context, dir string, maxAge time.Duration) int {
	c.mu.Lock()
	now := c.now()
	c.forget(now)
	entry := c.entries[dir]
	if entry == nil {
		entry = &hostStatusEntry{count: -1}
		c.entries[dir] = entry
	}
	entry.usedAt = now
	if entry.done == nil && (entry.readAt.IsZero() || now.Sub(entry.readAt) >= entry.interval(maxAge)) {
		entry.done = make(chan struct{})
		go c.read(dir, entry, now)
	}
	done := entry.done
	c.mu.Unlock()

	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	return entry.count
}

// read counts the uncommitted files of dir into entry and closes entry.done.
func (c *hostStatusCache) read(dir string, entry *hostStatusEntry, started time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	count, err := c.count(ctx, dir)
	cancel()
	if err != nil {
		count = -1 // Not a repository (any more), git missing, too slow: unknown.
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	entry.count = count
	entry.readAt = started
	entry.previousTook = entry.took
	entry.took = c.now().Sub(started)
	close(entry.done)
	entry.done = nil
}

// interval returns the time from the start of the last read to the next: maxAge, but at
// least long enough that the working tree rests hostStatusSpacing times as long as the
// shorter of the last two reads took. The first read and a single slow one never space.
func (e *hostStatusEntry) interval(maxAge time.Duration) time.Duration {
	return max(maxAge, (hostStatusSpacing+1)*min(e.took, e.previousTook))
}

// forget drops the entries not asked for within hostStatusForget and not being read.
// c.mu must be held.
func (c *hostStatusCache) forget(now time.Time) {
	for dir, entry := range c.entries {
		if entry.done == nil && now.Sub(entry.usedAt) >= hostStatusForget {
			delete(c.entries, dir)
		}
	}
}
