package main

import (
	"context"
	"sync"
	"time"

	"github.com/kastl-dev/kastl/internal/gitsync"
	"github.com/kastl-dev/kastl/internal/tui"
)

// otherBranchesCache keeps the result of otherVMBranches per project folder while the
// branch heads of the host and the fetched VM branches stay the same: kastl ui scans every
// VM every few seconds, and the check runs a few git commands per VM branch, while the
// fingerprint is a single git for-each-ref.
type otherBranchesCache struct {
	mu      sync.Mutex
	entries map[string]otherBranchesEntry
}

// otherBranchesEntry is a cached result and what it was computed for.
type otherBranchesEntry struct {
	// current is the host branch checked out, fingerprint the BranchesFingerprint.
	current, fingerprint string
	others               []tui.BranchCommits
	unchecked            int
	// usedAt is when it was last asked for (see forget).
	usedAt time.Time
}

// newOtherBranchesCache returns an empty cache.
func newOtherBranchesCache() *otherBranchesCache {
	return &otherBranchesCache{entries: make(map[string]otherBranchesEntry)}
}

// get returns otherVMBranches for the project of repo with the branch current checked
// out, from the cache if no branch head changed. A nil cache computes every time.
func (c *otherBranchesCache) get(ctx context.Context, repo gitsync.Repo, current string) ([]tui.BranchCommits, int) {
	if c == nil {
		others, unchecked, _ := otherVMBranches(ctx, repo, current) // Best effort: none on errors.
		return others, unchecked
	}
	fingerprint, err := repo.BranchesFingerprint(ctx)
	if err != nil {
		others, unchecked, _ := otherVMBranches(ctx, repo, current) // Best effort: none on errors.
		return others, unchecked
	}
	c.mu.Lock()
	entry, ok := c.entries[repo.Dir]
	hit := ok && entry.current == current && entry.fingerprint == fingerprint
	if hit {
		entry.usedAt = time.Now()
		c.entries[repo.Dir] = entry
	}
	c.mu.Unlock()
	if hit {
		return entry.others, entry.unchecked
	}

	others, unchecked, err := otherVMBranches(ctx, repo, current)
	if err != nil || ctx.Err() != nil {
		return others, unchecked // Failed or possibly cut short: not cached.
	}
	c.mu.Lock()
	now := time.Now()
	for dir, old := range c.entries {
		// Projects not shown any more (VM destroyed, project moved).
		if now.Sub(old.usedAt) >= hostStatusForget {
			delete(c.entries, dir)
		}
	}
	c.entries[repo.Dir] = otherBranchesEntry{current: current, fingerprint: fingerprint, others: others, unchecked: unchecked, usedAt: now}
	c.mu.Unlock()
	return others, unchecked
}
