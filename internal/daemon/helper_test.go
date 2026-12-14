package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/desertbit/closer/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/fswatch"
	"github.com/kastl-dev/kastl/internal/gitguard"
	"github.com/kastl-dev/kastl/internal/vmfs"
)

// newWatchDaemon returns a daemon that only records warnings into path.
func newWatchDaemon(t *testing.T, path string) *Daemon {
	t.Helper()
	cl := closer.New()
	t.Cleanup(func() { _ = cl.Close() })
	return &Daemon{
		Closer:   cl,
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		warnings: &warningList{path: path},
		chExited: make(chan struct{}),

		guardRescanInterval: 20 * time.Millisecond,
	}
}

func TestWatchReportsCrashedHelper(t *testing.T) {
	path := filepath.Join(t.TempDir(), "warnings.json")
	d := newWatchDaemon(t, path)

	proc, err := startHelper(exec.Command("sh", "-c", "exit 3"))
	require.NoError(t, err)
	d.watch(proc, "passt ended: the VM has no network")

	require.Eventually(t, func() bool { return len(d.warnings.list()) == 1 }, 5*time.Second, 10*time.Millisecond)
	warnings, err := ReadWarnings(path)
	require.NoError(t, err)
	assert.Equal(t, []string{"passt ended: the VM has no network (exit status 3); run 'kastl restart'"}, warnings)
}

func TestWatchIgnoresStopOnShutdown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "warnings.json")
	d := newWatchDaemon(t, path)

	proc, err := startHelper(exec.Command("sleep", "60"))
	require.NoError(t, err)
	d.watch(proc, "virtiofsd ended")

	// The daemon closes first, then stops its helpers (OnClose hooks).
	require.NoError(t, d.Close())
	proc.stop(5 * time.Second)
	time.Sleep(50 * time.Millisecond) // Give a wrongly firing watcher the chance to record.

	assert.Empty(t, d.warnings.list())
	assert.NoFileExists(t, path)
}

func TestHelperStopKillsAfterTimeout(t *testing.T) {
	// The shell ignores SIGTERM, so stop has to kill it.
	proc, err := startHelper(exec.Command("sh", "-c", "trap '' TERM; sleep 60"))
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond) // Let the shell install the trap.

	start := time.Now()
	proc.stop(200 * time.Millisecond)
	assert.Less(t, time.Since(start), 5*time.Second)
	select {
	case <-proc.exited:
	default:
		t.Fatal("helper not reaped")
	}
}

func TestReadWarnings(t *testing.T) {
	dir := t.TempDir()

	warnings, err := ReadWarnings(filepath.Join(dir, "missing.json"))
	require.NoError(t, err)
	assert.Empty(t, warnings)

	broken := filepath.Join(dir, "broken.json")
	require.NoError(t, os.WriteFile(broken, []byte("{"), 0o600))
	_, err = ReadWarnings(broken)
	assert.Error(t, err)

	list := &warningList{path: filepath.Join(dir, "warnings.json")}
	list.add("first")
	list.add("second")
	warnings, err = ReadWarnings(list.path)
	require.NoError(t, err)
	assert.Equal(t, []string{"first", "second"}, warnings)
}

func TestWatchIgnoresHelperEndingWithTheVM(t *testing.T) {
	path := filepath.Join(t.TempDir(), "warnings.json")
	d := newWatchDaemon(t, path)

	// The guest powered off: cloud-hypervisor disconnects, the helper ends, and the VMM is
	// reaped a moment later.
	proc, err := startHelper(exec.Command("true"))
	require.NoError(t, err)
	d.watch(proc, "virtiofsd ended")
	<-proc.exited
	time.Sleep(100 * time.Millisecond)
	close(d.chExited)

	time.Sleep(helperExitGrace + 200*time.Millisecond)
	assert.Empty(t, d.warnings.list())
	assert.NoFileExists(t, path)
}

func TestGuardTargets(t *testing.T) {
	dirs, trees := guardTargets([]fswatch.Event{
		{Path: "out/x/.git", Mask: unix.IN_CREATE | unix.IN_ISDIR},
		{Path: "out/y/HEAD", Mask: unix.IN_MOVED_TO},
		{Path: "out/y/refs", Mask: unix.IN_CREATE | unix.IN_ISDIR},
		{Path: ".git", Mask: unix.IN_CREATE},
		{Path: "out/file", Mask: unix.IN_CREATE},
		{Path: "out/x/.git", Mask: unix.IN_DELETE},
		{Path: "moved", Mask: unix.IN_MOVED_TO | unix.IN_ISDIR},
		{Path: "lost", Mask: fswatch.Rescan},
		// Inside a .git (git init writing): the directory containing the .git is checked.
		{Path: "out/z/.git/HEAD", Mask: unix.IN_CREATE},
		{Path: "out/z/.git/objects/pack", Mask: unix.IN_CREATE | unix.IN_ISDIR},
		{Path: "out/z/.git", Mask: fswatch.Rescan},
		// Names a case-insensitive filesystem may resolve to a marker.
		{Path: "fold/objectſ", Mask: unix.IN_CREATE},
		{Path: "zw/.g\u200bit/HEAD", Mask: unix.IN_CREATE},
		{Path: "ntfs/commondır", Mask: unix.IN_CREATE},
		{Path: "plain/notes.txt", Mask: unix.IN_CREATE},
	})
	assert.Equal(t, []string{"out/x", "out/y", "", "out/z", "fold", "zw", "ntfs"}, dirs)
	assert.Equal(t, []string{"out/y/refs", "moved", "lost"}, trees)
}

func TestGuardLimitsMatchWatch(t *testing.T) {
	// Directories the watch skips as too deep must be those the guard does not check.
	assert.Equal(t, fswatch.MaxDirPath, gitguard.MaxDirPath)
}

// startGuardLoop runs guardLoop for source until the test ends and returns its queue and
// a channel closed when the loop calls watchEnded.
func startGuardLoop(
	t *testing.T,
	d *Daemon,
	source string,
	events <-chan []fswatch.Event,
	incomplete func() bool,
) (queue *changeQueue, watchEnded <-chan struct{}) {
	t.Helper()
	guard, err := gitguard.Open(source)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	queue = newChangeQueue()
	ended := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		report := d.newGuardReport(source, d.logger)
		d.guardLoop(ctx, guard, events, incomplete, func() { close(ended) }, queue, report)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = guard.Close()
	})
	return queue, ended
}

// waitQueued waits until queue holds events and returns them.
func waitQueued(t *testing.T, queue *changeQueue) []fswatch.Event {
	t.Helper()
	select {
	case <-queue.ready:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "no events queued")
	}
	pending, _ := queue.take()
	return pending
}

func TestGuardRepositories(t *testing.T) {
	source := t.TempDir()
	// Existing before the VM started: kastl start refuses it; it may be the user's own.
	require.NoError(t, os.MkdirAll(filepath.Join(source, "early", ".git"), 0o755))
	d := newWatchDaemon(t, filepath.Join(t.TempDir(), "warnings.json"))
	d.guardRescanInterval = time.Hour

	in := make(chan []fswatch.Event)
	queue, _ := startGuardLoop(t, d, source, in, func() bool { return false })

	require.NoError(t, os.MkdirAll(filepath.Join(source, "late", ".git"), 0o755))
	batch := []fswatch.Event{{Path: "late/.git", Mask: unix.IN_CREATE | unix.IN_ISDIR}}
	in <- batch
	assert.Equal(t, batch, waitQueued(t, queue), "events are passed on")

	assert.DirExists(t, filepath.Join(source, "early", ".git"), "only new repositories are renamed")
	assert.DirExists(t, filepath.Join(source, "late", ".git.kastl-blocked"))
	assert.Equal(t, []string{
		"renamed Git repository late/.git to late/.git.kastl-blocked in the writable mount " + source +
			": Git on the host could run commands from its config",
	}, d.warnings.list())

	// Further repositories update the warning of the share instead of adding one each.
	for i := range 3 * maxWarnings {
		rel := fmt.Sprintf("more%d/.git", i)
		require.NoError(t, os.MkdirAll(filepath.Join(source, rel), 0o755))
		in <- []fswatch.Event{{Path: rel, Mask: unix.IN_CREATE | unix.IN_ISDIR}}
		waitQueued(t, queue)
	}
	last := fmt.Sprintf("more%d", 3*maxWarnings-1)
	assert.Equal(t, []string{
		fmt.Sprintf("renamed %d Git repositories in the writable mount %s, the latest %s/.git to %s/.git.kastl-blocked: "+
			"Git on the host could run commands from their config", 3*maxWarnings+1, source, last, last),
	}, d.warnings.list())

	// The host's own warnings are still recorded.
	d.warnings.add("passt ended")
	assert.Contains(t, d.warnings.list(), "passt ended")
}

func TestGuardReport(t *testing.T) {
	source := t.TempDir()
	d := newWatchDaemon(t, filepath.Join(t.TempDir(), "warnings.json"))
	var logs strings.Builder
	report := d.newGuardReport(source, slog.New(slog.NewTextHandler(&logs, nil)))

	report.add(gitguard.Result{Problems: []gitguard.Problem{{Path: "d/.git", Err: errors.New("rename: read-only file system")}}}, nil)
	warnings := d.warnings.list()
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "checking the writable mount "+source+" for Git repositories failed 1 times")
	assert.Contains(t, warnings[0], "d/.git: rename: read-only file system")
	data, err := os.ReadFile(d.warnings.path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "read-only file system", "recorded for kastl status and kastl ui")

	// The guest decides how often: the log gets the first ones, then summaries.
	for i := range 10 * guardLogFirst {
		report.add(gitguard.Result{
			Findings: []gitguard.Finding{{Path: fmt.Sprintf("r%d/.git", i), Blocked: fmt.Sprintf("r%d/.git.kastl-blocked", i)}},
			Problems: []gitguard.Problem{{Path: "p", Err: errors.New("stat: input/output error")}},
		}, nil)
	}
	assert.Equal(t, guardLogFirst, strings.Count(logs.String(), "msg=\"renamed a Git repository"))
	assert.Equal(t, guardLogFirst, strings.Count(logs.String(), "msg=\"check writable mount for Git repositories failed\""))
	assert.Equal(t, 1, strings.Count(logs.String(), "msg=\"renamed more Git repositories"), "one summary per interval")
	assert.Equal(t, 1, strings.Count(logs.String(), "failed more often"))

	report.summarize(true)
	assert.Equal(t, 2, strings.Count(logs.String(), "msg=\"renamed more Git repositories"), "the rest when the guard stops")
	last := 10*guardLogFirst - 1
	assert.Contains(t, logs.String(), fmt.Sprintf("total=%d latest=r%d/.git", 10*guardLogFirst, last))
	report.summarize(true)
	assert.Equal(t, 2, strings.Count(logs.String(), "msg=\"renamed more Git repositories"), "nothing left")

	assert.Eventually(t, func() bool {
		read, err := ReadWarnings(d.warnings.path)
		return err == nil && len(read) == 2 && strings.Contains(read[0], fmt.Sprintf("failed %d times", 10*guardLogFirst+1)) &&
			strings.Contains(read[1], fmt.Sprintf("renamed %d Git repositories", 10*guardLogFirst))
	}, 5*time.Second, 10*time.Millisecond, "the coalesced write follows")

	report.add(gitguard.Result{TooDeep: 3}, nil)
	report.add(gitguard.Result{TooDeep: 3}, nil)
	assert.Equal(t, 1, strings.Count(logs.String(), "exceeds PATH_MAX"), "logged once")
}

func TestFullCheckDue(t *testing.T) {
	now := time.Now()
	assert.True(t, fullCheckDue(now, time.Time{}, 0), "first check")
	assert.True(t, fullCheckDue(now, now.Add(-time.Second), 100*time.Millisecond))
	assert.False(t, fullCheckDue(now, now.Add(-time.Second), time.Second), "took long: pause")
	assert.True(t, fullCheckDue(now, now.Add(-guardRescanPause*time.Second), time.Second))
}

func TestWarningListIsBounded(t *testing.T) {
	list := &warningList{}
	for i := 0; i < 3*maxWarnings; i++ {
		list.add("warning")
	}
	warnings := list.list()
	require.Len(t, warnings, maxWarnings+1)
	assert.Equal(t, "further warnings omitted, see the daemon log", warnings[maxWarnings])
}

func TestWarningListSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "warnings.json")
	list := &warningList{path: path, writeInterval: 200 * time.Millisecond}
	list.set("a", "a1")
	read, err := ReadWarnings(path)
	require.NoError(t, err)
	assert.Equal(t, []string{"a1"}, read, "the first is written at once")

	list.set("b", "b1")
	list.set("a", "a2")
	assert.Equal(t, []string{"a2", "b1"}, list.list())
	read, err = ReadWarnings(path)
	require.NoError(t, err)
	assert.Equal(t, []string{"a1"}, read, "the guest's warnings are written at most every interval")
	assert.Eventually(t, func() bool {
		read, err := ReadWarnings(path)
		return err == nil && slices.Equal(read, []string{"a2", "b1"})
	}, 5*time.Second, 10*time.Millisecond)

	list.set("a", "a3")
	list.add("host")
	read, err = ReadWarnings(path)
	require.NoError(t, err)
	assert.Equal(t, []string{"host", "a3", "b1"}, read, "host warnings are written at once, with the pending ones")

	// After the stop nothing writes the file again, also not a pending write.
	list.set("b", "b2")
	list.stop()
	require.NoError(t, os.Remove(path))
	time.Sleep(400 * time.Millisecond)
	list.add("late")
	list.set("c", "c1")
	assert.NoFileExists(t, path)
}
func TestGuardRepositoriesRescansIncompleteShares(t *testing.T) {
	tests := []struct {
		name string
		// incomplete is the state of the watch; events nil means no watch at all.
		incomplete bool
		noWatch    bool
		want       bool
	}{
		{name: "complete", want: false},
		{name: "incomplete", incomplete: true, want: true},
		{name: "not watched", noWatch: true, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := t.TempDir()
			d := newWatchDaemon(t, "")
			var events chan []fswatch.Event
			if !tt.noWatch {
				events = make(chan []fswatch.Event)
			}
			startGuardLoop(t, d, source, events, func() bool { return tt.incomplete })

			// Created in a directory beyond the watch limit: no event arrives.
			require.NoError(t, os.MkdirAll(filepath.Join(source, "unwatched", ".git"), 0o755))
			time.Sleep(20 * d.guardRescanInterval)

			_, err := os.Stat(filepath.Join(source, "unwatched", ".git.kastl-blocked"))
			assert.Equal(t, tt.want, err == nil, "renamed only by the periodic check of incomplete shares")
		})
	}
}

func TestGuardRepositoriesAfterWatchEnded(t *testing.T) {
	source := t.TempDir()
	d := newWatchDaemon(t, "")
	events := make(chan []fswatch.Event)
	_, ended := startGuardLoop(t, d, source, events, func() bool { return false })

	close(events) // The watch failed (e.g. read error of the inotify instance).
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "end of the watch not reported")
	}
	require.NoError(t, os.MkdirAll(filepath.Join(source, "x", ".git"), 0o755))
	assert.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(source, "x", ".git.kastl-blocked"))
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "checked periodically instead")
}

// stallingReporter holds every report until its context ends, like a stuck guest agent.
type stallingReporter struct {
	calls atomic.Int32
}

func (r *stallingReporter) ReportChanges(ctx context.Context, _ string, _ []fswatch.Event) error {
	r.calls.Add(1)
	<-ctx.Done()
	return ctx.Err()
}

func TestForwardChangesGuardNotThrottledByReports(t *testing.T) {
	source := t.TempDir()
	d := newWatchDaemon(t, "")
	d.guardRescanInterval = time.Hour
	guard, err := gitguard.Open(source)
	require.NoError(t, err)
	defer guard.Close()

	forwarding := closer.New()
	guarding := closer.New()
	reporter := &stallingReporter{}
	d.forwardChanges(forwarding, guarding, vmfs.Share{Source: source, Tag: "t"}, guard, reporter)
	defer func() {
		require.NoError(t, forwarding.Close())
		require.NoError(t, guarding.Close())
	}()

	// The initial walk of the watch runs in the background: wait until it reports.
	probe := 0
	require.Eventually(t, func() bool {
		probe++
		rel := filepath.Join(fmt.Sprint("probe", probe), ".git")
		require.NoError(t, os.MkdirAll(filepath.Join(source, rel), 0o755))
		time.Sleep(20 * time.Millisecond)
		_, err := os.Stat(filepath.Join(source, rel+".kastl-blocked"))
		return err == nil
	}, 5*time.Second, time.Millisecond)

	require.Eventually(t, func() bool { return reporter.calls.Load() == 1 }, 5*time.Second, time.Millisecond)

	// The first report stalls; every new repository is still renamed at once.
	for i := range 5 {
		rel := filepath.Join(fmt.Sprint("d", i), ".git")
		require.NoError(t, os.MkdirAll(filepath.Join(source, rel), 0o755))
		assert.Eventually(t, func() bool {
			_, err := os.Stat(filepath.Join(source, rel+".kastl-blocked"))
			return err == nil
		}, 2*time.Second, 10*time.Millisecond, rel)
	}
	assert.Equal(t, int32(1), reporter.calls.Load(), "one stalled report, nothing piles up")
}

func TestForwardChangesWithoutWatch(t *testing.T) {
	source := t.TempDir()
	path := filepath.Join(t.TempDir(), "warnings.json")
	d := newWatchDaemon(t, path)
	d.guardRescanInterval = time.Hour
	guard, err := gitguard.Open(source)
	require.NoError(t, err)
	require.NoError(t, guard.Close()) // DupRoot fails: the share cannot be watched.

	guarding := closer.New()
	defer guarding.Close()
	forwarding := closer.New()
	defer forwarding.Close()
	d.forwardChanges(forwarding, guarding, vmfs.Share{Source: source}, guard, &stallingReporter{})

	warnings := d.warnings.list()
	require.NotEmpty(t, warnings)
	assert.Contains(t, warnings[0], "watching the writable mount "+source+" failed")
	assert.Contains(t, warnings[0], "only renamed every 10s")
	// Checked at once, not only after the interval (here with the closed guard, so it fails).
	require.Eventually(t, func() bool { return len(d.warnings.list()) == 2 }, 5*time.Second, 10*time.Millisecond)
	assert.Contains(t, d.warnings.list()[1], "bad file descriptor")
}

func TestStopHelpersConcurrently(t *testing.T) {
	var helpers []*helper
	for range 3 {
		// Ignores SIGTERM: every helper needs the whole timeout.
		cmd := exec.Command("sh", "-c", "trap '' TERM; sleep 30")
		h, err := startHelper(cmd)
		require.NoError(t, err)
		helpers = append(helpers, h)
	}
	time.Sleep(100 * time.Millisecond) // Let the shells install the trap.

	start := time.Now()
	stopHelpers(helpers, 300*time.Millisecond)
	assert.Less(t, time.Since(start), 2*time.Second, "not one timeout after the other")
	for _, h := range helpers {
		select {
		case <-h.exited:
		default:
			assert.Fail(t, "helper not stopped")
		}
	}
}

func TestHelperWaitForFile(t *testing.T) {
	dir := t.TempDir()

	// The helper creates its socket (a plain file is enough for the wait).
	socket := filepath.Join(dir, "ok.sock")
	h, err := startHelper(exec.Command("sh", "-c", `touch "$0"; sleep 10`, socket))
	require.NoError(t, err)
	defer h.stop(time.Second)
	require.NoError(t, h.waitForFile(socket, 5*time.Second))

	// The helper ends before, e.g. the network filter could not be installed: the wait
	// fails at once instead of after the timeout.
	h, err = startHelper(exec.Command("sh", "-c", "exit 3"))
	require.NoError(t, err)
	start := time.Now()
	err = h.waitForFile(filepath.Join(dir, "never.sock"), 10*time.Second)
	require.ErrorContains(t, err, "ended before creating")
	assert.ErrorContains(t, err, "exit status 3")
	assert.Less(t, time.Since(start), 5*time.Second)

	// The helper runs but never creates the socket.
	h, err = startHelper(exec.Command("sleep", "10"))
	require.NoError(t, err)
	defer h.stop(time.Second)
	err = h.waitForFile(filepath.Join(dir, "slow.sock"), 200*time.Millisecond)
	require.ErrorContains(t, err, "did not appear within 200ms")
}

func TestHelperWaitForContent(t *testing.T) {
	dir := t.TempDir()
	// The file exists at once, its content follows later (like the PID file of pasta).
	path := filepath.Join(dir, "pid")
	h, err := startHelper(exec.Command("sh", "-c", `: >"$0"; sleep 0.3; echo 42 >"$0"; sleep 10`, path))
	require.NoError(t, err)
	defer h.stop(time.Second)
	require.NoError(t, h.waitForContent(path, 5*time.Second))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "42\n", string(data))

	// An empty file is not enough.
	empty := filepath.Join(dir, "empty")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	h, err = startHelper(exec.Command("sleep", "10"))
	require.NoError(t, err)
	defer h.stop(time.Second)
	err = h.waitForContent(empty, 200*time.Millisecond)
	require.ErrorContains(t, err, "did not appear within 200ms")
}

func TestGuardMergesWaitingBatches(t *testing.T) {
	source := t.TempDir()
	d := newWatchDaemon(t, filepath.Join(t.TempDir(), "warnings.json"))
	d.guardRescanInterval = time.Hour

	// Batches that queued up while the guard was busy, then the watch ended.
	require.NoError(t, os.MkdirAll(filepath.Join(source, "a", ".git"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(source, "b", ".git"), 0o755))
	first := []fswatch.Event{{Path: "a/.git", Mask: unix.IN_CREATE | unix.IN_ISDIR}}
	second := []fswatch.Event{{Path: "b/.git", Mask: unix.IN_CREATE | unix.IN_ISDIR}}
	in := make(chan []fswatch.Event, 2)
	in <- first
	in <- second
	close(in)

	queue, ended := startGuardLoop(t, d, source, in, func() bool { return false })
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the end of the watch was not noticed")
	}
	assert.Equal(t, append(slices.Clone(first), second...), waitQueued(t, queue), "one round, events passed on")
	assert.DirExists(t, filepath.Join(source, "a", ".git.kastl-blocked"))
	assert.DirExists(t, filepath.Join(source, "b", ".git.kastl-blocked"))
}
