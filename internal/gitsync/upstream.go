package gitsync

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// DefaultPushRemote is the remote a branch without upstream is pushed to.
const DefaultPushRemote = "origin"

// UpstreamStatus describes how a host branch relates to the remote it is pushed to
// with 'git push' (e.g. origin), as of the last fetch from that remote. The VM remote is
// never an upstream here: commits reach the VM with 'kastl push'.
type UpstreamStatus struct {
	// Upstream is the configured upstream, e.g. origin/main; "" if the branch has none.
	Upstream string
	// Remote is the remote 'git push' sends the branch to: the remote of Upstream, or
	// DefaultPushRemote if the branch has no upstream yet. "" if there is none.
	Remote string
	// MergeRef is the branch on Remote that Upstream tracks (branch.<name>.merge, e.g.
	// refs/heads/main); "" without upstream.
	MergeRef string
	// Ahead counts the commits of the branch missing on Upstream, or without upstream (or
	// with a missing remote-tracking branch), the commits on no branch of Remote.
	Ahead int
	// Behind counts the commits of Upstream missing in the branch.
	Behind int
}

// NeedsPush reports whether the branch has commits that are not pushed to Remote.
func (s UpstreamStatus) NeedsPush() bool {
	return s.Remote != "" && s.Ahead > 0
}

// UpstreamStatus returns the push state of the local branch. It only reads local refs;
// remote-tracking branches are as fresh as the last fetch from the remote.
func (r Repo) UpstreamStatus(ctx context.Context, branch string) (UpstreamStatus, error) {
	q := r.quiet()
	ref := "refs/heads/" + branch

	remote, _ := q.git(ctx, "config", "--get", "branch."+branch+".remote") // Unset: no upstream.
	merge, _ := q.git(ctx, "config", "--get", "branch."+branch+".merge")
	if remote == RemoteName || remote == "." {
		// Tracks the VM or a local branch: nothing to push with git push.
		return UpstreamStatus{}, nil
	}

	if remote != "" && merge != "" {
		status := UpstreamStatus{
			Upstream: remote + "/" + strings.TrimPrefix(merge, "refs/heads/"),
			Remote:   remote,
			MergeRef: merge,
		}
		tracking, err := q.git(ctx, "rev-parse", "--symbolic-full-name", branch+"@{upstream}") // Branch names never start with "-".
		if err != nil || tracking == "" {
			// Never fetched or deleted on the remote: count what no branch of it has.
			status.Ahead, err = q.countNotOnRemote(ctx, ref, remote)
			return status, err
		}
		status.Upstream = strings.TrimPrefix(tracking, "refs/remotes/")

		out, err := q.git(ctx, "rev-list", "--left-right", "--count", ref+"..."+tracking, "--")
		if err != nil {
			return UpstreamStatus{}, fmt.Errorf("count commits between %s and %s: %w", branch, status.Upstream, err)
		}
		_, err = fmt.Sscanf(out, "%d %d", &status.Ahead, &status.Behind)
		if err != nil {
			return UpstreamStatus{}, fmt.Errorf("parse commit counts %q: %w", out, err)
		}
		return status, nil
	}

	// No upstream yet: the branch would be pushed to the default remote, if it exists.
	out, err := q.git(ctx, "remote")
	if err != nil {
		return UpstreamStatus{}, fmt.Errorf("list remotes: %w", err)
	}
	if !slices.Contains(strings.Fields(out), DefaultPushRemote) {
		return UpstreamStatus{}, nil
	}
	status := UpstreamStatus{Remote: DefaultPushRemote}
	status.Ahead, err = q.countNotOnRemote(ctx, ref, DefaultPushRemote)
	return status, err
}

// countNotOnRemote counts the commits of ref that are on no remote-tracking branch of remote.
func (r Repo) countNotOnRemote(ctx context.Context, ref, remote string) (int, error) {
	// A pattern without wildcard implies /*: all branches of the remote.
	out, err := r.git(ctx, "rev-list", "--count", ref, "--not", "--remotes="+remote, "--")
	if err != nil {
		return 0, fmt.Errorf("count commits of %s not on %s: %w", ref, remote, err)
	}
	var count int
	_, err = fmt.Sscanf(out, "%d", &count)
	if err != nil {
		return 0, fmt.Errorf("parse commit count %q: %w", out, err)
	}
	return count, nil
}

// ConfiguredPushRemote returns the remote 'git push' uses for branch instead of its
// upstream's remote: branch.<name>.pushRemote, else remote.pushDefault; "" if neither is set.
func (r Repo) ConfiguredPushRemote(ctx context.Context, branch string) (string, error) {
	q := r.quiet()
	for _, key := range []string{"branch." + branch + ".pushRemote", "remote.pushDefault"} {
		value, err := q.git(ctx, "config", "--get", key)
		if err == nil && value != "" {
			return value, nil
		}
	}
	return "", nil
}
