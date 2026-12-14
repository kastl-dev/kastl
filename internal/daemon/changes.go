package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/desertbit/closer/v4"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/agentclient"
	"github.com/kastl-dev/kastl/internal/fswatch"
	"github.com/kastl-dev/kastl/internal/gitguard"
	"github.com/kastl-dev/kastl/internal/vmfs"
)

const (
	// changeBatchDelay groups host changes before they are sent to the guest, so bursts
	// (checkouts, builds) need few requests and repeated changes are sent once.
	changeBatchDelay = 100 * time.Millisecond
	// maxChangeEvents bounds the events of one request; more are coalesced into rescans
	// of the affected directories.
	maxChangeEvents = 1000
	// guardRescanInterval is how often a writable share is checked completely for Git
	// repositories while its watches are incomplete or it is not watched at all (see
	// guardLoop).
	guardRescanInterval = 10 * time.Second
	// guardRescanPause is how many times as long as the last complete check took the next
	// periodic one waits at least (see fullCheckDue).
	guardRescanPause = 9
	// guardLogFirst is how many renames and how many problems of a share are logged one
	// by one; later ones are logged as summaries at most every guardLogInterval. The guest
	// decides how often they happen, the daemon log must not grow without bound.
	guardLogFirst    = 20
	guardLogInterval = time.Minute
	// reportBackoffMin and reportBackoffMax bound the wait before the next report of host
	// changes after a failed one; the wait doubles on every consecutive failure. A guest
	// that stalls every request must not be flooded with retries.
	reportBackoffMin = time.Second
	reportBackoffMax = 30 * time.Second
)

// changeReporter sends changes the host made on a share to the guest.
type changeReporter interface {
	ReportChanges(ctx context.Context, tag string, events []fswatch.Event) error
}

// forwardChanges watches the share on the host and reports its changes to the guest,
// whose file watchers cannot see them through virtiofs, until forwarding closes. Failures
// only stop the forwarding of this share, never the VM.
//
// A writable share also has a guard (nil for read-only ones), which renames the Git
// repositories the guest creates in it (see guardLoop) until guarding closes, which
// should be after the guest stopped. The guard never waits for the forwarding: a guest
// that stalls the reports must not delay it. The whole share is checked once the initial
// walk of the watch finished (entries created before their directory was watched produce
// no event), or at once if the watch cannot start or fails during that walk. A share that
// is not watched is then checked completely every guardRescanInterval, with a warning.
func (d *Daemon) forwardChanges(
	forwarding, guarding closer.Closer,
	share vmfs.Share,
	guard *gitguard.Guard,
	reporter changeReporter,
) {
	var (
		logger = d.logger.With("component", "changes", "source", share.Source)
		// watching runs the watch and the guard; a routine that ends closes its closer.
		watching closer.Closer
		// The tree closes its own closer when it fails; the guard must keep running.
		treeCl closer.Closer
		tree   *fswatch.Tree
		err    error
	)
	if guard != nil {
		watching = closer.OneWay(guarding)
		treeCl = closer.OneWay(watching)
		// The directory the guard holds, not the path: the guest may have replaced it.
		var rootFD int
		rootFD, err = guard.DupRoot()
		if err == nil {
			tree, err = fswatch.NewTreeAt(treeCl, rootFD, share.Source, logger)
		} else {
			_ = treeCl.Close() // Unused.
		}
	} else {
		watching = closer.OneWay(forwarding)
		treeCl = closer.OneWay(watching)
		tree, err = fswatch.NewTree(treeCl, share.Source, logger)
	}
	if err != nil && guard == nil {
		logger.Warn("watch share failed, host changes are not reported to the guest", "err", err)
		_ = watching.Close() // Only releases the child closer.
		return
	}

	var (
		report     = d.newGuardReport(share.Source, logger)
		queue      = newChangeQueue()
		watched    = err == nil
		events     <-chan []fswatch.Event
		incomplete = func() bool { return false }
	)
	if !watched {
		report.watchFailed(err)
	} else {
		events = tree.Events()
		incomplete = tree.Incomplete
		forwarder := closer.OneWay(forwarding)
		closer.Routine(forwarder, func() error {
			ctx, cancel := closer.ContextWithCancel(forwarder)
			defer cancel()
			send := func(ctx context.Context, events []fswatch.Event) error {
				return reporter.ReportChanges(ctx, share.Tag, events)
			}
			forwardLoop(ctx, queue, defaultForwardTiming(), send, logger)
			// Nothing takes the changes any more (guest does not support them, or the
			// forwarding closed); the guard keeps running.
			queue.stop()
			return nil
		})
	}

	closer.Routine(watching, func() error {
		defer queue.close()
		ctx, cancel := closer.ContextWithCancel(watching)
		defer cancel()
		if guard == nil {
			passEvents(ctx, events, queue)
			return nil
		}
		watchEnded := func() {
			<-treeCl.ClosedChan()
			// The events also end when the guard stops (shutdown), before ctx is done.
			if watching.IsClosing() {
				return
			}
			report.watchFailed(treeCl.CloseErr())
		}
		if watched {
			// Entries created in a directory before its watch existed (the guest boots
			// during the initial walk) produce no event: check everything once.
			select {
			case <-ctx.Done():
				return nil
			case <-treeCl.ClosedChan(): // Failed during the walk; guardLoop checks periodically.
			case <-tree.Ready():
			}
		}
		// Also at once if the share is not watched: the next periodic check is far.
		result, err := guard.Neutralize(ctx, "")
		if ctx.Err() == nil {
			report.add(result, err)
		}
		d.guardLoop(ctx, guard, events, incomplete, watchEnded, queue, report)
		return nil
	})
}

// passEvents passes the events of a read-only share to queue until events is closed or
// ctx is done.
func passEvents(ctx context.Context, events <-chan []fswatch.Event, queue *changeQueue) {
	for {
		select {
		case <-ctx.Done():
			return
		case batch, ok := <-events:
			if !ok {
				return
			}
			queue.push(batch)
		}
	}
}

// changeQueue buffers changes between the guard and the forwarder without ever blocking
// the guard: changes beyond a bound are coalesced into rescans (fswatch.Coalesce), at
// worst a single rescan of the root.
type changeQueue struct {
	mx      sync.Mutex
	pending []fswatch.Event
	// closed is set when no more changes come; stopped when nobody takes them any more.
	closed  bool
	stopped bool
	// ready has a token while changes are pending or the queue was closed.
	ready chan struct{}
}

// newChangeQueue returns an empty queue.
func newChangeQueue() *changeQueue {
	return &changeQueue{ready: make(chan struct{}, 1)}
}

// push adds a batch of changes.
func (q *changeQueue) push(batch []fswatch.Event) {
	if len(batch) == 0 {
		return
	}
	q.mx.Lock()
	if q.closed || q.stopped {
		q.mx.Unlock()
		return
	}
	q.pending = append(q.pending, batch...)
	// Bound the memory while a report is slow or during long bursts.
	if len(q.pending) > 4*maxChangeEvents {
		q.pending = fswatch.Coalesce(q.pending, maxChangeEvents)
	}
	q.mx.Unlock()
	q.signal()
}

// take returns and removes the pending changes, and whether the queue was closed.
func (q *changeQueue) take() ([]fswatch.Event, bool) {
	q.mx.Lock()
	defer q.mx.Unlock()
	pending := q.pending
	q.pending = nil
	return pending, q.closed
}

// close marks the end of the changes; the pending ones can still be taken.
func (q *changeQueue) close() {
	q.mx.Lock()
	q.closed = true
	q.mx.Unlock()
	q.signal()
}

// stop drops the pending and all further changes: nobody reports them.
func (q *changeQueue) stop() {
	q.mx.Lock()
	defer q.mx.Unlock()
	q.stopped = true
	q.pending = nil
}

// signal makes ready hold a token.
func (q *changeQueue) signal() {
	select {
	case q.ready <- struct{}{}:
	default: // A token is pending already.
	}
}

// forwardTiming are the delays of forwardLoop.
type forwardTiming struct {
	// delay groups changes after the first one.
	delay time.Duration
	// backoffMin and backoffMax bound the wait after a failed report.
	backoffMin, backoffMax time.Duration
}

// defaultForwardTiming returns the timing of the daemon.
func defaultForwardTiming() forwardTiming {
	return forwardTiming{delay: changeBatchDelay, backoffMin: reportBackoffMin, backoffMax: reportBackoffMax}
}

// forwardLoop takes the changes of queue timing.delay after the first one, coalesces and
// sends them, until ctx is done or queue is closed and empty. After a failed send it waits
// with an exponential backoff; the changes meanwhile are coalesced in the queue. It stops
// if the guest does not support changes.
func forwardLoop(
	ctx context.Context,
	queue *changeQueue,
	timing forwardTiming,
	send func(context.Context, []fswatch.Event) error,
	logger *slog.Logger,
) {
	var (
		// reached is set after the first successful send; failures before are expected
		// while the guest boots.
		reached bool
		failing bool
		backoff time.Duration
	)
	for {
		select {
		case <-ctx.Done():
			return
		case <-queue.ready:
		}
		if !sleepContext(ctx, max(timing.delay, backoff)) {
			return
		}
		pending, closed := queue.take()
		if len(pending) == 0 {
			if closed {
				return
			}
			continue
		}

		batch := fswatch.Coalesce(pending, maxChangeEvents)
		err := send(ctx, batch)
		switch {
		case errors.Is(err, agentclient.ErrChangesNotSupported):
			logger.Info("guest does not support host change notifications, not reporting them", "err", err)
			return
		case err != nil && ctx.Err() == nil:
			// The changes are lost, which only delays their discovery by guest file watchers.
			switch {
			case !reached:
				logger.Debug("report host changes failed, guest not ready", "events", len(batch), "err", err)
			case !failing:
				logger.Warn("report host changes failed", "events", len(batch), "err", err)
			}
			failing = true
			if backoff == 0 {
				backoff = timing.backoffMin
			} else {
				backoff = min(2*backoff, timing.backoffMax)
			}
		case err == nil:
			reached = true
			failing = false
			backoff = 0
		}
		if closed {
			return
		}
	}
}

// sleepContext waits for d and reports whether ctx is still not done.
func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// guardLoop renames every Git repository the guest creates in the writable share of guard
// (see gitguard), so Git on the host never picks up its config, and passes the events on to
// queue, which never blocks. Only what appears while the VM runs is renamed: kastl start
// refuses writable shares that contain a repository (requireNoRepositories), which may be
// the user's own. While the share is not watched completely (incomplete) or not at all
// (events nil or closed; watchEnded is called then), it is checked completely every
// guardRescanInterval, but never for more than about a tenth of the time (see
// fullCheckDue). It returns when ctx is done, which also ends a running check.
func (d *Daemon) guardLoop(
	ctx context.Context,
	guard *gitguard.Guard,
	events <-chan []fswatch.Event,
	incomplete func() bool,
	watchEnded func(),
	queue *changeQueue,
	report *guardReport,
) {
	ticker := time.NewTicker(d.guardRescanInterval)
	defer ticker.Stop()
	defer report.summarize(true)

	var (
		// lastFullEnd is when the last complete check ended, lastFullTook how long it took.
		lastFullEnd  time.Time
		lastFullTook time.Duration
	)
	check := func(result gitguard.Result, err error) {
		if ctx.Err() != nil {
			return // Ended by the stop, not a failure.
		}
		report.add(result, err)
	}
	for {
		var batch []fswatch.Event
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			report.summarize(false)
			// Without complete events (watch limit, unreadable directories, no watch),
			// new repositories in unwatched directories are only found this way.
			if (events == nil || incomplete()) && fullCheckDue(time.Now(), lastFullEnd, lastFullTook) {
				start := time.Now()
				check(guard.Neutralize(ctx, ""))
				lastFullEnd = time.Now()
				lastFullTook = lastFullEnd.Sub(start)
			}
			continue
		case b, ok := <-events:
			if !ok {
				events = nil // Checked periodically from now on.
				if ctx.Err() == nil {
					watchEnded()
				}
				continue
			}
			batch = b
		}
		// Everything that queued up during the last checks is handled as one: each tree is
		// walked once however many events the guest caused for it, and a new .git waits
		// one round, not a queue of repeated walks.
		var open bool
		batch, open = drainBatches(batch, events)
		if !open {
			events = nil
			if ctx.Err() == nil {
				watchEnded()
			}
		}

		dirs, trees := guardTargets(batch)
		for _, rel := range dirs { // First: renaming a .git covers its content.
			check(guard.NeutralizeDir(ctx, rel))
		}
		for _, rel := range trees {
			check(guard.Neutralize(ctx, rel))
		}
		queue.push(batch)
	}
}

// maxDrainedEvents bounds the events drainBatches merges into one round (memory; the watch
// refills the channel while it drains). A read batch holds at most about 8000 events
// (64 KiB of raw events, each at least 16 bytes, at most two events each).
const maxDrainedEvents = 16384

// drainBatches appends the batches already waiting in events to batch, without waiting
// for more, until batch holds maxDrainedEvents. open is false if events was closed (the
// watch ended).
func drainBatches(batch []fswatch.Event, events <-chan []fswatch.Event) (merged []fswatch.Event, open bool) {
	for len(batch) < maxDrainedEvents {
		select {
		case b, ok := <-events:
			if !ok {
				return batch, false
			}
			batch = append(batch, b...)
		default:
			return batch, true
		}
	}
	return batch, true
}

// fullCheckDue reports whether a periodic complete check may start at now: only after a
// pause of guardRescanPause times the duration of the last one (took), which ended at
// lastEnd. The guest decides how large and deep the share is, and how often the watch is
// incomplete; checks must not run back to back.
func fullCheckDue(now, lastEnd time.Time, took time.Duration) bool {
	return now.Sub(lastEnd) >= time.Duration(guardRescanPause)*took
}

// guardReport records what the guard of one share did as daemon warnings and in the
// daemon log. The guest decides how often that happens, so every kind takes a single
// warning of the share that counts and names the latest case (warningList.set): the
// host's own warnings are never crowded out. The log gets the first guardLogFirst renames
// and problems, later ones as a summary at most every guardLogInterval.
type guardReport struct {
	warnings *warningList
	source   string
	logger   *slog.Logger

	// renamed and problems count the cases; only the guard routine uses the report.
	renamed  int
	problems int
	// unloggedRenamed and unloggedProblems count the cases not logged since the last
	// summary of their kind (renamedSummary, problemSummary), lastFinding and lastProblem
	// are the latest of them.
	unloggedRenamed  int
	lastFinding      gitguard.Finding
	renamedSummary   time.Time
	unloggedProblems int
	lastProblem      error
	problemSummary   time.Time
	// tooDeepLogged is set once directories too deep for Git were logged.
	tooDeepLogged bool
}

// newGuardReport returns the report of the share source.
func (d *Daemon) newGuardReport(source string, logger *slog.Logger) *guardReport {
	return &guardReport{warnings: d.warnings, source: source, logger: logger}
}

// add records the result of a check.
func (r *guardReport) add(result gitguard.Result, err error) {
	for _, f := range result.Findings {
		r.renamed++
		if r.renamed <= guardLogFirst {
			r.logger.Warn("renamed a Git repository the guest created in a writable mount", "path", f.Path, "renamed", f.Blocked)
		} else {
			r.unloggedRenamed++
			r.lastFinding = f
		}
	}
	if len(result.Findings) > 0 {
		latest := result.Findings[len(result.Findings)-1]
		if r.renamed == 1 {
			r.warnings.set("guard-renamed:"+r.source, fmt.Sprintf(
				"renamed Git repository %s to %s in the writable mount %s: Git on the host could run commands from its config",
				latest.Path, latest.Blocked, r.source))
		} else {
			r.warnings.set("guard-renamed:"+r.source, fmt.Sprintf(
				"renamed %d Git repositories in the writable mount %s, the latest %s to %s: Git on the host could run commands from their config",
				r.renamed, r.source, latest.Path, latest.Blocked))
		}
	}

	failures := make([]error, 0, len(result.Problems)+1)
	for _, problem := range result.Problems {
		failures = append(failures, problem)
	}
	if err != nil {
		failures = append(failures, err)
	}
	for _, failure := range failures {
		r.problems++
		if r.problems <= guardLogFirst {
			r.logger.Warn("check writable mount for Git repositories failed", "err", failure)
		} else {
			r.unloggedProblems++
			r.lastProblem = failure
		}
	}
	if len(failures) > 0 {
		r.warnings.set("guard-failed:"+r.source, fmt.Sprintf(
			"checking the writable mount %s for Git repositories failed %d times, the latest: %v; "+
				"Git on the host could run commands from a repository the guest created there",
			r.source, r.problems, failures[len(failures)-1]))
	}

	if result.TooDeep > 0 && !r.tooDeepLogged {
		r.tooDeepLogged = true
		r.logger.Info("not checking directories of the writable mount for Git repositories whose path exceeds PATH_MAX: "+
			"Git on the host cannot use them", "directories", result.TooDeep)
	}
	r.summarize(false)
}

// summarize logs the renames and problems not logged one by one since the last summary of
// their kind, at most every guardLogInterval unless final (the guard stops).
func (r *guardReport) summarize(final bool) {
	now := time.Now()
	due := func(last time.Time) bool {
		return final || now.Sub(last) >= guardLogInterval
	}
	if r.unloggedRenamed > 0 && due(r.renamedSummary) {
		r.logger.Warn("renamed more Git repositories the guest created in a writable mount",
			"count", r.unloggedRenamed, "total", r.renamed, "latest", r.lastFinding.Path, "renamed", r.lastFinding.Blocked)
		r.unloggedRenamed = 0
		r.renamedSummary = now
	}
	if r.unloggedProblems > 0 && due(r.problemSummary) {
		r.logger.Warn("check writable mount for Git repositories failed more often",
			"count", r.unloggedProblems, "total", r.problems, "latest", r.lastProblem)
		r.unloggedProblems = 0
		r.problemSummary = now
	}
}

// watchFailed records that the share is not (or no longer) watched; err may be nil.
func (r *guardReport) watchFailed(err error) {
	reason := "see the daemon log"
	if err != nil {
		reason = err.Error()
	}
	r.logger.Warn("watch writable mount failed, checking it periodically for Git repositories", "err", err)
	r.warnings.set("guard-watch:"+r.source, fmt.Sprintf(
		"watching the writable mount %s failed (%s): host changes are not reported to the guest, "+
			"and Git repositories the guest creates there are only renamed every %s; run 'kastl restart'",
		r.source, reason, guardRescanInterval))
}

// guardTargets returns the directories to check after the events: the parents of new
// entries that can make a directory a repository (dirs), and new directories, which may
// bring a whole tree (moved in), rescanned ones and directories whose permissions changed
// (trees): one that becomes searchable again reveals what the guard could not reach (or
// was hidden from it before it was watched). Trees below another tree of the same events
// are left out. Anything inside a .git is checked as the directory containing that .git:
// renaming the .git covers its content, and its half-written content (git init) is not
// reported as a bare repository.
func guardTargets(events []fswatch.Event) (dirs, trees []string) {
	seenDirs := make(map[string]bool)
	seenTrees := make(map[string]bool)
	addDir := func(rel string) {
		if !seenDirs[rel] {
			seenDirs[rel] = true
			dirs = append(dirs, rel)
		}
	}
	addTree := func(rel string) {
		if !seenTrees[rel] {
			seenTrees[rel] = true
			trees = append(trees, rel)
		}
	}
	for _, e := range events {
		if outer, inside := outsideGitDir(e.Path); inside || gitguard.IsGitDirName(path.Base(e.Path)) {
			if !inside {
				outer = parentDir(e.Path) // The .git itself.
			}
			if e.IsRescan() || e.Mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0 {
				addDir(outer)
			}
			continue
		}
		if e.IsRescan() {
			addTree(e.Path)
			continue
		}
		if e.Mask&(unix.IN_ATTRIB|unix.IN_ISDIR) == unix.IN_ATTRIB|unix.IN_ISDIR {
			addTree(e.Path)
		}
		if e.Mask&(unix.IN_CREATE|unix.IN_MOVED_TO) == 0 {
			continue
		}
		// Names a case-insensitive filesystem may resolve to a marker, see gitguard.
		if gitguard.MayBeMarker(path.Base(e.Path)) {
			addDir(parentDir(e.Path))
		}
		if e.Mask&unix.IN_ISDIR != 0 {
			addTree(e.Path)
		}
	}
	trees = slices.DeleteFunc(trees, func(rel string) bool {
		for parent := rel; parent != ""; {
			parent = parentDir(parent)
			if seenTrees[parent] {
				return true // Checked with its parent.
			}
		}
		return false
	})
	return dirs, trees
}

// outsideGitDir returns the directory containing the outermost .git component (any case,
// see gitguard.IsGitDirName) of rel, and whether rel is inside (below) such a .git.
func outsideGitDir(rel string) (string, bool) {
	parts := strings.Split(rel, "/")
	for i, part := range parts[:len(parts)-1] {
		if gitguard.IsGitDirName(part) {
			return strings.Join(parts[:i], "/"), true
		}
	}
	return "", false
}

// parentDir returns the parent of rel, "" for the root.
func parentDir(rel string) string {
	parent := path.Dir(rel)
	if parent == "." {
		return ""
	}
	return parent
}
