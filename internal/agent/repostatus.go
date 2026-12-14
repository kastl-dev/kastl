package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// repoStatusTimeout bounds the git commands of one status read.
	repoStatusTimeout = 30 * time.Second
	// repoStatusMinAge is the minimum age of a cached status before git runs again,
	// whatever maxAge the host asks for.
	repoStatusMinAge = 5 * time.Second
	// freshDirtyTimeout bounds the working tree status of a fresh read (getFresh): the host
	// waits 5 s at shutdown (shutdownRepoStatusTimeout in internal/daemon).
	freshDirtyTimeout = 3 * time.Second
	// repoStatusMaxOutput bounds the output read from one git command.
	repoStatusMaxOutput = 4 << 20
	// repoStatusMaxTags and repoStatusMaxTagBytes (names plus hashes) bound the tags in a
	// status: the host reads at most 1 MiB, and too many or too long tags must not cost the
	// rest of the status. With more, the tags stay unknown (Tags is nil).
	repoStatusMaxTags     = 2000
	repoStatusMaxTagBytes = 256 << 10
)

// RepoStatusResponse is returned by the repository status endpoint.
type RepoStatusResponse struct {
	// Available is false if the repository does not exist (yet) or its status is unknown.
	Available bool `json:"available"`
	// Heads maps the branch names to their commit hashes.
	Heads map[string]string `json:"heads,omitempty"`
	// Tags maps the tag names to the object they point to (the tag object of an annotated
	// tag, the commit of a lightweight one). Never nil in an available status, so the host
	// can tell no tags ({}) from an agent that does not report them, or too many (null).
	// No omitempty: that would drop the empty map as well.
	Tags map[string]string `json:"tags"`
	// Dirty counts the changed and untracked files in the working tree.
	Dirty int `json:"dirty"`
	// DirtyUnknown is set if a fresh status could not count them in time and no earlier
	// read did either: Dirty is 0 then, which does not mean a clean working tree.
	DirtyUnknown bool `json:"dirtyUnknown,omitempty"`
	// UnixNano is when the status was read.
	UnixNano int64 `json:"unixNano,omitempty"`
	// Fresh is set if the request asked for a fresh status (query fresh=1) and this one
	// was read entirely after the request arrived.
	Fresh bool `json:"fresh,omitempty"`
}

// gitRunner runs git with args in the repository and returns its stdout.
type gitRunner func(ctx context.Context, args ...string) ([]byte, error)

// repoStatus reads the status of the guest repository copy and caches it. At most one
// read runs at a time; it continues in the background if the request gives up waiting.
type repoStatus struct {
	logger *slog.Logger
	git    gitRunner

	mx   sync.Mutex
	last RepoStatusResponse
	// at is when last was stored, started when its read began: a read that began earlier
	// never replaces it (see storeLocked).
	at, started time.Time
	pending     chan struct{}
}

// newRepoStatus returns a repoStatus reading the repository with git.
func newRepoStatus(logger *slog.Logger, git gitRunner) *repoStatus {
	return &repoStatus{
		logger: logger,
		git:    git,
	}
}

// get returns a status not older than maxAge. If it has to be read and ctx ends first,
// the last status is returned, which may be older.
func (s *repoStatus) get(ctx context.Context, maxAge time.Duration) RepoStatusResponse {
	maxAge = max(maxAge, repoStatusMinAge)

	s.mx.Lock()
	if !s.at.IsZero() && time.Since(s.at) <= maxAge {
		last := s.last
		s.mx.Unlock()
		return last
	}
	pending := s.startLocked()
	s.mx.Unlock()

	select {
	case <-pending:
	case <-ctx.Done():
	}

	s.mx.Lock()
	defer s.mx.Unlock()
	return s.last
}

// getFresh returns the status read after the call, ignoring the cache and any read in
// progress: the host asks for it right before the guest shuts down, to tell what a destroy
// would lose (a cached status could predate the host's last fetch), and after a push, so
// the UI sees the pushed branches and tags at once. The branch heads and tags are always
// read (cheap); the working tree status gets at most freshDirtyTimeout, since the host
// waits only a few seconds, and otherwise the last known count is used, or DirtyUnknown is
// set if no read succeeded so far. A complete status (the count read too) also replaces
// the cache. ok is false if ctx ended before the heads were read.
func (s *repoStatus) getFresh(ctx context.Context) (status RepoStatusResponse, ok bool) {
	started := time.Now()
	heads, tags, err := readRefs(ctx, s.git)
	if ctx.Err() != nil {
		return RepoStatusResponse{}, false
	}
	if err != nil {
		s.logger.Debug("read repository heads", "err", err)
		return RepoStatusResponse{Fresh: true}, true // No repository (yet).
	}
	dirtyCtx, cancel := context.WithTimeout(ctx, freshDirtyTimeout)
	dirty, err := readDirty(dirtyCtx, s.git)
	cancel()
	status = RepoStatusResponse{Available: true, Heads: heads, Tags: tags, Dirty: dirty, UnixNano: time.Now().UnixNano()}
	s.mx.Lock()
	if err == nil {
		s.storeLocked(status, started) // Fresh stays unset in the cache.
	} else {
		s.logger.Debug("read repository status, using the last count", "err", err)
		// Only a successful read is Available; a failed one stores the zero status.
		status.Dirty, status.DirtyUnknown = s.last.Dirty, !s.last.Available
	}
	s.mx.Unlock()
	status.Fresh = true
	return status, true
}

// storeLocked caches status, read from started on, unless the cached one was read later
// (a slow read that began before a fresh one must not bring back an older state). s.mx
// must be held.
func (s *repoStatus) storeLocked(status RepoStatusResponse, started time.Time) {
	if started.Before(s.started) {
		return
	}
	s.last, s.at, s.started = status, time.Now(), started
}

// startLocked starts a read unless one is pending and returns the channel closed when the
// pending read ends. s.mx must be held.
func (s *repoStatus) startLocked() chan struct{} {
	if s.pending == nil {
		s.pending = make(chan struct{})
		go s.read(s.pending)
	}
	return s.pending
}

// read reads the status, stores it and closes done.
func (s *repoStatus) read(done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), repoStatusTimeout)
	defer cancel()

	started := time.Now()
	status, err := readRepoStatus(ctx, s.git)
	if err != nil {
		s.logger.Debug("read repository status", "err", err)
	}

	s.mx.Lock()
	s.storeLocked(status, started)
	s.pending = nil
	s.mx.Unlock()
	close(done)
}

// readRepoStatus reads the branch heads and tags and counts the uncommitted files. It
// takes no locks in the repository, so it never disturbs git commands of the user.
func readRepoStatus(ctx context.Context, git gitRunner) (RepoStatusResponse, error) {
	heads, tags, err := readRefs(ctx, git)
	if err != nil {
		return RepoStatusResponse{}, err
	}
	dirty, err := readDirty(ctx, git)
	if err != nil {
		return RepoStatusResponse{}, err
	}
	return RepoStatusResponse{Available: true, Heads: heads, Tags: tags, Dirty: dirty, UnixNano: time.Now().UnixNano()}, nil
}

// readDirty counts the changed and untracked files of the working tree.
func readDirty(ctx context.Context, git gitRunner) (int, error) {
	out, err := git(ctx, "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=normal")
	if err != nil {
		return 0, fmt.Errorf("status: %w", err)
	}
	// Porcelain v1 quotes names with newlines, so every line is one file.
	return strings.Count(string(out), "\n"), nil
}

// readRefs reads the branch heads and the tags (cheap, unlike the status of the working
// tree). tags is nil if there are more than repoStatusMaxTags or repoStatusMaxTagBytes.
func readRefs(ctx context.Context, git gitRunner) (heads, tags map[string]string, err error) {
	refs, err := git(ctx, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads/", "refs/tags/")
	if err != nil {
		return nil, nil, fmt.Errorf("list branches and tags: %w", err)
	}
	heads = make(map[string]string)
	tags = make(map[string]string)
	tagBytes := 0
	for _, line := range strings.Split(string(refs), "\n") {
		hash, ref, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		branch, isBranch := strings.CutPrefix(ref, "refs/heads/")
		if isBranch && branch != "" {
			heads[branch] = hash
		}
		tag, isTag := strings.CutPrefix(ref, "refs/tags/")
		if isTag && tag != "" {
			tags[tag] = hash
			tagBytes += len(tag) + len(hash)
		}
	}
	if len(tags) > repoStatusMaxTags || tagBytes > repoStatusMaxTagBytes {
		tags = nil
	}
	return heads, tags, nil
}

// userGitRunner returns a gitRunner that runs git as the login user in the repository at
// repoDir. git never runs as root: the repository and its config belong to the user, and
// settings like core.fsmonitor run commands.
func userGitRunner(r *reaper, u *guestUser, env []string, repoDir string) gitRunner {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		git := lookPath("git", systemPath)
		if git == "" {
			return nil, errors.New("git not found")
		}
		_, err := os.Stat(filepath.Join(repoDir, ".git"))
		if err != nil {
			return nil, fmt.Errorf("no repository at %s: %w", repoDir, err)
		}

		cmd := exec.Command(git, append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(userCommandEnv(u, env), "GIT_TERMINAL_PROMPT=0")
		cmd.Dir = u.Home
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Credential: &syscall.Credential{
				Uid:    uint32(u.UID),
				Gid:    uint32(u.GID),
				Groups: supplementaryGroups(u.Name),
			},
		}
		return runOutput(ctx, r, cmd)
	}
}

// errOutputTooLarge is returned by runOutput if a command writes more than
// repoStatusMaxOutput bytes.
var errOutputTooLarge = errors.New("output too large")

// runOutput runs cmd through the reaper and returns its stdout (stderr is discarded).
// The command is killed when ctx ends. More than repoStatusMaxOutput bytes of output are
// an error (errOutputTooLarge), never a truncated result that would be parsed wrongly:
// the pipe is closed, so the command gets EPIPE instead of blocking on a full pipe.
func runOutput(ctx context.Context, r *reaper, cmd *exec.Cmd) ([]byte, error) {
	// The reaper never calls cmd.Wait, so stdout must be a file.
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create pipe: %w", err)
	}
	defer func() {
		_ = pr.Close() // Read side, nothing to flush.
	}()
	cmd.Stdout = pw

	status, err := r.start(cmd)
	_ = pw.Close() // The child holds its own copy; EOF follows its exit.
	if err != nil {
		return nil, err
	}

	type result struct {
		out []byte
		err error
	}
	read := make(chan result, 1)
	go func() {
		out, err := io.ReadAll(io.LimitReader(pr, repoStatusMaxOutput+1))
		if err == nil && len(out) > repoStatusMaxOutput {
			// Report before closing: the command fails with EPIPE only after the close,
			// so the result is ready when its exit status arrives.
			read <- result{err: errOutputTooLarge}
			_ = pr.Close() // Read side; the command gets EPIPE instead of blocking.
			return
		}
		read <- result{out: out, err: err}
	}()

	select {
	case ws := <-status:
		if ws.ExitStatus() != 0 || ws.Signaled() {
			select {
			case res := <-read:
				if errors.Is(res.err, errOutputTooLarge) {
					return nil, fmt.Errorf("%s: %w", cmd.Args[0], res.err)
				}
			default:
			}
			return nil, fmt.Errorf("%s exited with status %d", cmd.Args[0], ws.ExitStatus())
		}
	case <-ctx.Done():
		_ = cmd.Process.Kill() // Best effort; the reaper collects the process.
		return nil, ctx.Err()
	}

	// Children of the command could keep the pipe open: do not wait for them.
	select {
	case res := <-read:
		if errors.Is(res.err, errOutputTooLarge) {
			return nil, fmt.Errorf("%s: %w", cmd.Args[0], res.err)
		}
		if res.err != nil {
			return nil, fmt.Errorf("read output of %s: %w", cmd.Args[0], res.err)
		}
		return res.out, nil
	case <-time.After(time.Second):
		return nil, fmt.Errorf("output of %s not closed", cmd.Args[0])
	}
}

// repoStatusHandler returns the handler of the repository status endpoint. The query
// parameter maxAge (a Go duration) bounds the age of the returned status; fresh=1 asks
// for a status read after the request (see repoStatus.getFresh), or 503 if the request
// ends first.
func repoStatusHandler(logger *slog.Logger, status *repoStatus) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var resp RepoStatusResponse
		fresh := req.URL.Query().Get("fresh") == "1"
		switch {
		case status == nil:
			resp.Fresh = fresh // No repository: that is as fresh as it gets.
		case fresh:
			var ok bool
			resp, ok = status.getFresh(req.Context())
			if !ok {
				http.Error(w, "repository status not read in time", http.StatusServiceUnavailable)
				return
			}
		default:
			maxAge, err := time.ParseDuration(req.URL.Query().Get("maxAge"))
			if err != nil || maxAge < 0 {
				http.Error(w, "invalid maxAge", http.StatusBadRequest)
				return
			}
			resp = status.get(req.Context(), maxAge)
		}

		w.Header().Set("Content-Type", "application/json")
		err := json.NewEncoder(w).Encode(resp)
		if err != nil {
			logger.Warn("write repository status response", "err", err)
		}
	}
}

// guestRepoDir resolves the repository copy relative to the user's home. It returns ""
// if no repository is configured.
func guestRepoDir(u *guestUser, homePath string) (string, error) {
	if homePath == "" {
		return "", nil
	}
	if !filepath.IsLocal(homePath) {
		return "", fmt.Errorf("repository path %q leaves the home directory", homePath)
	}
	return filepath.Join(u.Home, homePath), nil
}
