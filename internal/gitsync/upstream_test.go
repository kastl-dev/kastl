package gitsync

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newClonedRepo returns a host repository cloned from a new bare origin, with main
// tracking origin/main, and the path of the origin.
func newClonedRepo(t *testing.T) (string, string) {
	t.Helper()
	src := newHostRepo(t)
	origin := filepath.Join(t.TempDir(), "origin.git")
	gitIn(t, src, "clone", "-q", "--bare", src, origin)
	dir := filepath.Join(t.TempDir(), "clone")
	gitIn(t, src, "clone", "-q", origin, dir)
	return dir, origin
}

func TestUpstreamStatus(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(t *testing.T) (dir, branch string)
		want   UpstreamStatus
		noPush bool
	}{
		{
			name: "in sync with upstream",
			setup: func(t *testing.T) (string, string) {
				dir, _ := newClonedRepo(t)
				return dir, "main"
			},
			want:   UpstreamStatus{Upstream: "origin/main", Remote: "origin", MergeRef: "refs/heads/main"},
			noPush: true,
		},
		{
			name: "ahead of upstream",
			setup: func(t *testing.T) (string, string) {
				dir, _ := newClonedRepo(t)
				commitFile(t, dir, "a.txt", "a")
				commitFile(t, dir, "b.txt", "b")
				return dir, "main"
			},
			want: UpstreamStatus{Upstream: "origin/main", Remote: "origin", MergeRef: "refs/heads/main", Ahead: 2},
		},
		{
			name: "ahead and behind upstream",
			setup: func(t *testing.T) (string, string) {
				dir, origin := newClonedRepo(t)
				other := filepath.Join(t.TempDir(), "other")
				gitIn(t, dir, "clone", "-q", origin, other)
				commitFile(t, other, "theirs.txt", "theirs")
				gitIn(t, other, "push", "-q", "origin", "main")
				gitIn(t, dir, "fetch", "-q")
				commitFile(t, dir, "mine.txt", "mine")
				return dir, "main"
			},
			want: UpstreamStatus{Upstream: "origin/main", Remote: "origin", MergeRef: "refs/heads/main", Ahead: 1, Behind: 1},
		},
		{
			name: "new branch without upstream",
			setup: func(t *testing.T) (string, string) {
				dir, _ := newClonedRepo(t)
				gitIn(t, dir, "switch", "-q", "-c", "feature")
				commitFile(t, dir, "f.txt", "f")
				return dir, "feature"
			},
			want: UpstreamStatus{Remote: "origin", Ahead: 1},
		},
		{
			name: "new branch without own commits",
			setup: func(t *testing.T) (string, string) {
				dir, _ := newClonedRepo(t)
				gitIn(t, dir, "switch", "-q", "-c", "feature")
				return dir, "feature"
			},
			want:   UpstreamStatus{Remote: "origin"},
			noPush: true,
		},
		{
			name: "upstream branch deleted on the remote",
			setup: func(t *testing.T) (string, string) {
				dir, _ := newClonedRepo(t)
				gitIn(t, dir, "push", "-q", "-u", "origin", "main:gone")
				gitIn(t, dir, "switch", "-q", "-c", "topic", "--track", "origin/gone")
				commitFile(t, dir, "t.txt", "t")
				gitIn(t, dir, "update-ref", "-d", "refs/remotes/origin/gone")
				return dir, "topic"
			},
			want: UpstreamStatus{Upstream: "origin/gone", Remote: "origin", MergeRef: "refs/heads/gone", Ahead: 1},
		},
		{
			name: "no remote at all",
			setup: func(t *testing.T) (string, string) {
				dir := newHostRepo(t)
				commitFile(t, dir, "a.txt", "a")
				return dir, "main"
			},
			want:   UpstreamStatus{},
			noPush: true,
		},
		{
			name: "upstream in the VM",
			setup: func(t *testing.T) (string, string) {
				dir, _ := newClonedRepo(t)
				gitIn(t, dir, "config", "branch.main.remote", RemoteName)
				commitFile(t, dir, "a.txt", "a")
				return dir, "main"
			},
			want:   UpstreamStatus{},
			noPush: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, branch := tt.setup(t)
			got, err := Repo{Dir: dir}.UpstreamStatus(context.Background(), branch)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, !tt.noPush, got.NeedsPush())
		})
	}
}
