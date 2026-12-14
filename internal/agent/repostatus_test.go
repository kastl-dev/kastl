package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// localGit returns a gitRunner running git as the test user in dir.
func localGit(dir string) gitRunner {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
	}
}

// gitIn runs git in dir and fails the test on error.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
}

func TestReadRepoStatus(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")

	// No commits yet: no heads, the untracked file counts.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644))
	status, err := readRepoStatus(context.Background(), localGit(dir))
	require.NoError(t, err)
	assert.True(t, status.Available)
	assert.Empty(t, status.Heads)
	assert.Equal(t, 1, status.Dirty)

	gitIn(t, dir, "add", "a.txt")
	gitIn(t, dir, "commit", "-q", "-m", "a")
	gitIn(t, dir, "branch", "feature/x")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("changed\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "new\nline.txt"), []byte("n\n"), 0o644))

	status, err = readRepoStatus(context.Background(), localGit(dir))
	require.NoError(t, err)
	assert.Len(t, status.Heads, 2)
	assert.Len(t, status.Heads["main"], 40)
	assert.Equal(t, status.Heads["main"], status.Heads["feature/x"])
	assert.Equal(t, 2, status.Dirty, "a name with a newline is one file")
	assert.NotNil(t, status.Tags, "no tags is known, not unknown")
	assert.Empty(t, status.Tags)

	gitIn(t, dir, "tag", "v1")
	gitIn(t, dir, "tag", "-a", "-m", "release", "v2")
	status, err = readRepoStatus(context.Background(), localGit(dir))
	require.NoError(t, err)
	assert.Equal(t, status.Heads["main"], status.Tags["v1"], "lightweight: the commit")
	assert.Len(t, status.Tags["v2"], 40)
	assert.NotEqual(t, status.Heads["main"], status.Tags["v2"], "annotated: the tag object")
	assert.Len(t, status.Heads, 2, "tags are no branches")
}

func TestReadRefsTooManyTags(t *testing.T) {
	var out []byte
	for i := range repoStatusMaxTags + 1 {
		out = fmt.Appendf(out, "0123456789012345678901234567890123456789 refs/tags/t%d\n", i)
	}
	out = append(out, "0123456789012345678901234567890123456789 refs/heads/main\n"...)
	git := func(context.Context, ...string) ([]byte, error) { return out, nil }

	heads, tags, err := readRefs(context.Background(), git)
	require.NoError(t, err)
	assert.Nil(t, tags, "too many tags are unknown")
	assert.Len(t, heads, 1)
}

func TestReadRepoStatusNoLock(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	// A held index lock makes every locking git command fail.
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "index.lock"), nil, 0o644))

	_, err := readRepoStatus(context.Background(), localGit(dir))
	assert.NoError(t, err)
}

func TestReadRepoStatusError(t *testing.T) {
	_, err := readRepoStatus(context.Background(), localGit(filepath.Join(t.TempDir(), "missing")))
	assert.Error(t, err)
}

func TestRepoStatusCaches(t *testing.T) {
	var calls atomic.Int32
	git := func(context.Context, ...string) ([]byte, error) {
		calls.Add(1)
		return nil, nil
	}
	status := newRepoStatus(slog.New(slog.NewTextHandler(io.Discard, nil)), git)

	first := status.get(context.Background(), time.Minute)
	assert.True(t, first.Available)
	assert.Equal(t, int32(2), calls.Load(), "for-each-ref and status")

	status.get(context.Background(), time.Minute)
	status.get(context.Background(), 0) // Below the minimum age: still cached.
	assert.Equal(t, int32(2), calls.Load())

	status.mx.Lock()
	status.at = time.Now().Add(-2 * time.Minute)
	status.mx.Unlock()
	status.get(context.Background(), time.Minute)
	assert.Equal(t, int32(4), calls.Load(), "stale status is read again")
}

func TestRepoStatusDoesNotBlockOnSlowGit(t *testing.T) {
	release := make(chan struct{})
	git := func(context.Context, ...string) ([]byte, error) {
		<-release
		return nil, errors.New("not a repository")
	}
	status := newRepoStatus(slog.New(slog.NewTextHandler(io.Discard, nil)), git)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	got := status.get(ctx, time.Minute)
	assert.False(t, got.Available, "unknown while the read runs")
	close(release)
}

func TestRepoStatusHandler(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	git := func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "for-each-ref" {
			return []byte("0123456789012345678901234567890123456789 refs/heads/main\n" +
				"abcdefabcdefabcdefabcdefabcdefabcdefabcd refs/tags/v1.0.0\n"), nil
		}
		return []byte(" M a.txt\n"), nil
	}

	tests := []struct {
		name       string
		status     *repoStatus
		query      string
		wantCode   int
		wantStatus RepoStatusResponse
	}{
		{
			name:     "status",
			status:   newRepoStatus(logger, git),
			query:    "maxAge=10s",
			wantCode: http.StatusOK,
			wantStatus: RepoStatusResponse{
				Available: true, Dirty: 1,
				Heads: map[string]string{"main": "0123456789012345678901234567890123456789"},
				Tags:  map[string]string{"v1.0.0": "abcdefabcdefabcdefabcdefabcdefabcdefabcd"},
			},
		},
		{name: "no repository", query: "maxAge=10s", wantCode: http.StatusOK},
		{
			name:     "fresh",
			status:   newRepoStatus(logger, git),
			query:    "maxAge=0s&fresh=1",
			wantCode: http.StatusOK,
			wantStatus: RepoStatusResponse{
				Available: true, Dirty: 1, Fresh: true,
				Heads: map[string]string{"main": "0123456789012345678901234567890123456789"},
				Tags:  map[string]string{"v1.0.0": "abcdefabcdefabcdefabcdefabcdefabcdefabcd"},
			},
		},
		{name: "fresh without repository", query: "fresh=1", wantCode: http.StatusOK, wantStatus: RepoStatusResponse{Fresh: true}},
		{name: "missing maxAge", status: newRepoStatus(logger, git), wantCode: http.StatusBadRequest},
		{name: "negative maxAge", status: newRepoStatus(logger, git), query: "maxAge=-1s", wantCode: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v1/repo-status?"+tt.query, nil)
			repoStatusHandler(logger, tt.status).ServeHTTP(rec, req)
			require.Equal(t, tt.wantCode, rec.Code)
			if tt.wantCode != http.StatusOK {
				return
			}
			var got RepoStatusResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			got.UnixNano = 0
			assert.Equal(t, tt.wantStatus, got)
		})
	}
}

func TestGuestRepoDir(t *testing.T) {
	u := &guestUser{Home: "/home/dev"}
	tests := []struct {
		name     string
		homePath string
		want     string
		wantErr  bool
	}{
		{name: "repository", homePath: "src/kastl", want: "/home/dev/src/kastl"},
		{name: "none", homePath: ""},
		{name: "absolute", homePath: "/etc", wantErr: true},
		{name: "leaves home", homePath: "../root", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := guestRepoDir(u, tt.homePath)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// startTestReaper starts a reaper for the test and stops it on cleanup, so it does not
// reap the children of later tests.
func startTestReaper(t *testing.T) *reaper {
	t.Helper()
	r := newReaper(slog.New(slog.NewTextHandler(io.Discard, nil)))
	done := make(chan struct{})
	go func() {
		r.run()
		close(done)
	}()
	t.Cleanup(func() {
		signal.Stop(r.sigChan)
		close(r.sigChan) // No signal is delivered after Stop returns.
		<-done
	})
	return r
}

func TestRunOutput(t *testing.T) {
	r := startTestReaper(t)

	tests := []struct {
		name    string
		script  string
		timeout time.Duration
		wantLen int
		wantOut string
		wantErr string
		wantIs  error
	}{
		{name: "output", script: "echo hello", wantOut: "hello\n"},
		{name: "exactly the limit", script: fmt.Sprintf("head -c %d /dev/zero", repoStatusMaxOutput), wantLen: repoStatusMaxOutput},
		{name: "too large", script: fmt.Sprintf("head -c %d /dev/zero", repoStatusMaxOutput+1), wantIs: errOutputTooLarge},
		{name: "endless output", script: "yes", wantIs: errOutputTooLarge},
		{name: "too large, write error ignored", script: fmt.Sprintf("head -c %d /dev/zero 2>/dev/null; exit 0", 2*repoStatusMaxOutput), wantIs: errOutputTooLarge},
		{name: "exit status", script: "echo partial; exit 3", wantErr: "exited with status 3"},
		{name: "timeout", script: "sleep 10", timeout: 100 * time.Millisecond, wantIs: context.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timeout := tt.timeout
			if timeout == 0 {
				timeout = 10 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			started := time.Now()
			out, err := runOutput(ctx, r, exec.Command("/bin/sh", "-c", tt.script))
			assert.Less(t, time.Since(started), 5*time.Second, "must not wait for a timeout")
			switch {
			case tt.wantIs != nil:
				require.Error(t, err)
				assert.ErrorIs(t, err, tt.wantIs)
				assert.Nil(t, out)
			case tt.wantErr != "":
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Nil(t, out)
			case tt.wantLen > 0:
				require.NoError(t, err)
				assert.Len(t, out, tt.wantLen)
			default:
				require.NoError(t, err)
				assert.Equal(t, tt.wantOut, string(out))
			}
		})
	}
}

func TestRunOutputStartError(t *testing.T) {
	r := startTestReaper(t)
	_, err := runOutput(context.Background(), r, exec.Command(filepath.Join(t.TempDir(), "missing")))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "start")
}

func TestRepoStatusFreshIgnoresCache(t *testing.T) {
	var refs, statuses atomic.Int32
	git := func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "for-each-ref" {
			refs.Add(1)
			return []byte("0123456789012345678901234567890123456789 refs/heads/main\n"), nil
		}
		if statuses.Add(1) == 1 {
			return []byte(" M a\n M b\n"), nil
		}
		return []byte(" M a\n"), nil
	}
	status := newRepoStatus(slog.New(slog.NewTextHandler(io.Discard, nil)), git)

	cached := status.get(context.Background(), time.Minute)
	require.Equal(t, 2, cached.Dirty)
	got, ok := status.getFresh(context.Background())
	require.True(t, ok)
	assert.True(t, got.Fresh)
	assert.True(t, got.Available)
	assert.Equal(t, map[string]string{"main": "0123456789012345678901234567890123456789"}, got.Heads)
	assert.Equal(t, 1, got.Dirty, "read again although cached")
	assert.Equal(t, int32(2), refs.Load())
	assert.False(t, status.get(context.Background(), time.Minute).Fresh, "only fresh requests are marked")
}

func TestRepoStatusFreshDoesNotWaitForRunningRead(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	var statuses atomic.Int32
	git := func(_ context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "status") && statuses.Add(1) == 1 {
			<-release // The slow full read in progress.
		}
		return []byte(" M a\n"), nil
	}
	status := newRepoStatus(slog.New(slog.NewTextHandler(io.Discard, nil)), git)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	status.get(ctx, time.Minute)
	cancel()

	started := time.Now()
	got, ok := status.getFresh(context.Background())
	require.True(t, ok)
	assert.True(t, got.Fresh)
	assert.Equal(t, 1, got.Dirty)
	assert.Less(t, time.Since(started), freshDirtyTimeout, "not waiting for the running read")
}

func TestRepoStatusFreshSlowWorkingTree(t *testing.T) {
	git := func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "status") {
			<-ctx.Done() // Larger than the time a fresh read may take.
			return nil, ctx.Err()
		}
		return []byte("0123456789012345678901234567890123456789 refs/heads/main\n"), nil
	}
	status := newRepoStatus(slog.New(slog.NewTextHandler(io.Discard, nil)), git)
	status.last = RepoStatusResponse{Available: true, Dirty: 7}
	got, ok := status.getFresh(context.Background())
	require.True(t, ok, "the heads are what counts")
	assert.Equal(t, 7, got.Dirty, "the last known count")
	assert.False(t, got.DirtyUnknown)
	assert.Len(t, got.Heads, 1)
	assert.True(t, status.at.IsZero(), "an incomplete status does not replace the cache")

	// No read succeeded before (none yet, or the last one failed): unknown, not clean.
	status.last = RepoStatusResponse{}
	got, ok = status.getFresh(context.Background())
	require.True(t, ok)
	assert.True(t, got.DirtyUnknown)
	assert.Equal(t, 0, got.Dirty)
}

func TestRepoStatusFreshErrors(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	noRepo := newRepoStatus(logger, func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("no repository")
	})
	got, ok := noRepo.getFresh(context.Background())
	require.True(t, ok)
	assert.Equal(t, RepoStatusResponse{Fresh: true}, got)

	slow := newRepoStatus(logger, func(ctx context.Context, _ ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, ok = slow.getFresh(ctx)
	assert.False(t, ok, "no stale status instead of a fresh one")
}

func TestReadRefsTagsTooLong(t *testing.T) {
	long := strings.Repeat("x", 1000)
	var out []byte
	for i := range repoStatusMaxTagBytes/1000 + 1 {
		out = fmt.Appendf(out, "0123456789012345678901234567890123456789 refs/tags/%s%d\n", long, i)
	}
	git := func(context.Context, ...string) ([]byte, error) { return out, nil }

	_, tags, err := readRefs(context.Background(), git)
	require.NoError(t, err)
	assert.Nil(t, tags, "long tag names must not push the status over the host's limit")
}

// taggableGit returns a gitRunner whose repository has the tag v1 once tagged is set (read
// when for-each-ref runs), and closes started at its first status call, which then waits
// for release if not nil.
func taggableGit(tagged *atomic.Bool, started, release chan struct{}) gitRunner {
	var statuses atomic.Int32
	return func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "for-each-ref" {
			refs := "0123456789012345678901234567890123456789 refs/heads/main\n"
			if tagged.Load() {
				refs += "abcdefabcdefabcdefabcdefabcdefabcdefabcd refs/tags/v1\n"
			}
			return []byte(refs), nil
		}
		if statuses.Add(1) == 1 {
			close(started)
			if release != nil {
				<-release
			}
		}
		return nil, nil
	}
}

func TestRepoStatusFreshReplacesCache(t *testing.T) {
	var tagged atomic.Bool
	status := newRepoStatus(slog.New(slog.NewTextHandler(io.Discard, nil)), taggableGit(&tagged, make(chan struct{}), nil))

	require.Empty(t, status.get(context.Background(), time.Minute).Tags)
	tagged.Store(true) // A push of the tag.
	got, ok := status.getFresh(context.Background())
	require.True(t, ok)
	assert.Contains(t, got.Tags, "v1")

	cached := status.get(context.Background(), time.Minute)
	assert.Contains(t, cached.Tags, "v1", "the next scan sees the pushed tag at once")
	assert.False(t, cached.Fresh, "only fresh requests are marked")
}

func TestRepoStatusOlderReadDoesNotReplaceFresh(t *testing.T) {
	var tagged atomic.Bool
	started, release := make(chan struct{}), make(chan struct{})
	status := newRepoStatus(slog.New(slog.NewTextHandler(io.Discard, nil)), taggableGit(&tagged, started, release))

	// A full read begins before the push and is still counting the working tree.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	status.get(ctx, time.Minute)
	<-started
	tagged.Store(true)
	got, ok := status.getFresh(context.Background())
	require.True(t, ok)
	require.Contains(t, got.Tags, "v1")

	status.mx.Lock()
	pending := status.pending
	status.mx.Unlock()
	close(release)
	<-pending
	assert.Contains(t, status.get(context.Background(), time.Minute).Tags, "v1",
		"the slow read began before the fresh one and must not bring back the old tags")
}
