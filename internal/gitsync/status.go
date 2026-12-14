package gitsync

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// UnfetchedBranches returns the sorted guest branches whose head differs from the fetched
// vm/<branch>, including branches never fetched. heads maps the guest branch names to
// their commit hashes. The comparison is exact (a branch moved back counts too), for the
// checks that the VM did not change after a fetch.
func (r Repo) UnfetchedBranches(ctx context.Context, heads map[string]string) ([]string, error) {
	fetched, err := r.fetchedHeads(ctx)
	if err != nil {
		return nil, err
	}

	var unfetched []string
	for name, hash := range heads {
		if fetched[name] != hash {
			unfetched = append(unfetched, name)
		}
	}
	slices.Sort(unfetched)
	return unfetched, nil
}

// BranchesWithUnfetchedCommits returns the sorted guest branches whose head is not
// contained in the fetched vm/<branch>, i.e. those a fetch would bring commits for. Unlike
// UnfetchedBranches, a head that is an ancestor of vm/<branch> counts as fetched: a cached
// guest status read before a push shows the older head while the push already moved
// vm/<branch>, and a branch the VM moved back has nothing new. For display only.
// Each such check runs git; the VM chooses how many branches it reports, so at most
// maxAncestorChecks run, each within ancestorCheckTimeout and only while ctx lasts, and
// further differing branches count as unfetched. first (the host's current branch, may be
// empty) is checked before the others, which follow sorted, so branches the VM names
// cannot use up the checks before it.
func (r Repo) BranchesWithUnfetchedCommits(ctx context.Context, heads map[string]string, first string) ([]string, error) {
	fetched, err := r.fetchedHeads(ctx)
	if err != nil {
		return nil, err
	}

	// Sorted, so the same branches are checked on every call.
	names := slices.Sorted(maps.Keys(heads))
	index := slices.Index(names, first)
	if index > 0 {
		names = slices.Insert(slices.Delete(names, index, index+1), 0, first)
	}
	var unfetched []string
	checks := 0
	for _, name := range names {
		hash := heads[name]
		if fetched[name] == hash {
			continue
		}
		// Only checks that run git count: hashes that are no object name cannot use them up.
		if fetched[name] == "" || !isObjectName(hash) || checks >= maxAncestorChecks || ctx.Err() != nil {
			unfetched = append(unfetched, name)
			continue
		}
		checks++
		if !r.isAncestor(ctx, hash, fetched[name]) {
			unfetched = append(unfetched, name)
		}
	}
	slices.Sort(unfetched)
	return unfetched, nil
}

const (
	// maxAncestorChecks bounds the git commands BranchesWithUnfetchedCommits runs per call.
	// After a push usually one branch differs; a few more cover pushes of several branches.
	maxAncestorChecks = 8
	// ancestorCheckTimeout bounds one ancestor check, so a few slow ones on a large history
	// do not use up the scan of a VM in kastl ui; a check that runs out counts as unfetched.
	ancestorCheckTimeout = 500 * time.Millisecond
)

// fetchedHeads maps the fetched VM branches (vm/<branch>) to their commit hashes.
func (r Repo) fetchedHeads(ctx context.Context) (map[string]string, error) {
	out, err := r.quiet().git(ctx, "for-each-ref", "--format=%(objectname) %(refname:lstrip=3)", remoteRefPrefix)
	if err != nil {
		return nil, fmt.Errorf("list fetched VM branches: %w", err)
	}

	fetched := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		hash, name, ok := strings.Cut(line, " ")
		if ok {
			fetched[name] = hash
		}
	}
	return fetched, nil
}

// isAncestor reports whether the guest commit hash is contained in the host commit
// descendant. hash comes from the VM: anything but a full object name is never passed to
// git (it could be an option). Any failure, typically a commit unknown on the host,
// reports false.
func (r Repo) isAncestor(ctx context.Context, hash, descendant string) bool {
	if !isObjectName(hash) {
		return false
	}
	// In a partial clone, git would fetch an unknown object from the promisor remote
	// (origin): the VM must not make the host contact it, with an object name of its
	// choosing, on every refresh of kastl ui.
	local := r.quiet()
	local.Env = append(slices.Clone(local.Env), "GIT_NO_LAZY_FETCH=1")
	ctx, cancel := context.WithTimeout(ctx, ancestorCheckTimeout)
	defer cancel()
	_, err := local.git(ctx, "merge-base", "--is-ancestor", hash, descendant)
	return err == nil
}

// isObjectName reports whether s is a full SHA-1 or SHA-256 object name in lower case.
func isObjectName(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	})
}

// UncommittedFiles counts the changed, staged and untracked (not ignored) files of the
// host working tree, like the agent counts them in the VM. Neither 'kastl push' nor
// 'git push' carries them. --no-optional-locks: a status read for display must not take
// the index lock from a git command the user runs at the same time.
func (r Repo) UncommittedFiles(ctx context.Context) (int, error) {
	// Without -z, porcelain v1 is one line per entry: a rename is "R old -> new" and
	// paths with a newline are quoted.
	out, err := r.quiet().gitRaw(ctx, "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=normal")
	if err != nil {
		return 0, fmt.Errorf("read working tree status: %w", err)
	}
	return strings.Count(out, "\n"), nil
}
