package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/kastl-dev/kastl/internal/state"
)

// helper is a process the VM depends on (passt, virtiofsd). It is reaped by its own
// goroutine, so its exit is noticed while the VM runs.
type helper struct {
	cmd *exec.Cmd
	// exited is closed once the process was reaped; err is its exit error, readable after.
	exited chan struct{}
	err    error
}

// startHelper starts cmd and reaps it in the background.
func startHelper(cmd *exec.Cmd) (*helper, error) {
	err := cmd.Start()
	if err != nil {
		return nil, err
	}
	h := &helper{cmd: cmd, exited: make(chan struct{})}
	go func() {
		h.err = cmd.Wait()
		close(h.exited)
	}()
	return h, nil
}

// stop sends SIGTERM, waits up to timeout and kills the process afterwards.
func (h *helper) stop(timeout time.Duration) {
	_ = h.cmd.Process.Signal(syscall.SIGTERM) // May already have exited.
	select {
	case <-h.exited:
	case <-time.After(timeout):
		_ = h.cmd.Process.Kill() // Last resort.
		<-h.exited
	}
}

// stopHelpers stops the helpers concurrently (see helper.stop), so stopping them takes at
// most timeout in total.
func stopHelpers(helpers []*helper, timeout time.Duration) {
	var wg sync.WaitGroup
	for _, h := range helpers {
		wg.Go(func() {
			h.stop(timeout)
		})
	}
	wg.Wait()
}

// watch reports an exit of the helper while the daemon is not closing as a warning:
// cloud-hypervisor does not reconnect to a restarted vhost-user backend, so the VM lacks
// the device (network, share) until it is restarted. The VM itself keeps running.
func (d *Daemon) watch(h *helper, warning string) {
	go func() {
		select {
		case <-h.exited:
		case <-d.ClosingChan():
			return
		}
		// A guest that powers off by itself ends cloud-hypervisor, whose vhost-user
		// disconnect ends passt and virtiofsd, possibly before the VMM is reaped.
		select {
		case <-d.chExited:
			return
		case <-d.ClosingChan():
			return // Stopped by the shutdown.
		case <-time.After(helperExitGrace):
		}
		status := "exited"
		if h.err != nil {
			status = h.err.Error()
		}
		d.logger.Error("helper process ended", "cmd", h.cmd.Path, "status", status)
		d.warnings.add(fmt.Sprintf("%s (%s); run 'kastl restart'", warning, status))
	}()
}

// warningList collects warnings of the running daemon and writes them to a file for the
// CLI (kastl status, kastl ui).
//
// Warnings the guest can trigger repeatedly (Git repositories in writable mounts) are
// recorded with set under a key of their own, which replaces the earlier text: they never
// count against the bound of the host's own warnings (add), which stay visible. Their
// writes are coalesced to one per writeInterval.
type warningList struct {
	mx    sync.Mutex
	path  string // "" keeps them in memory only.
	items []string
	// keyed are the warnings recorded with set, in the order of their first record.
	keyed []keyedWarning
	// onError reports a failed write.
	onError func(error)
	// writeInterval is the least time between two writes of set (0: warningWriteInterval).
	writeInterval time.Duration
	// lastWrite is when the file was written last; deferred is the pending write of set,
	// nil if none.
	lastWrite time.Time
	deferred  *time.Timer
	// stopped ends all writes (see stop).
	stopped bool
}

// keyedWarning is a warning recorded with warningList.set.
type keyedWarning struct {
	key  string
	text string
}

// add records a warning of the host and rewrites the file at once. At most maxWarnings are
// kept.
func (w *warningList) add(warning string) {
	w.mx.Lock()
	defer w.mx.Unlock()
	switch {
	case len(w.items) > maxWarnings:
		return // Bounded, should the host ever repeat a warning.
	case len(w.items) == maxWarnings:
		warning = "further warnings omitted, see the daemon log"
	}
	w.items = append(w.items, warning)
	w.write()
}

// set records warning under key, replacing an earlier warning with the same key (empty:
// none), and rewrites the file: at once if the last write is writeInterval ago, else when
// it is.
// The caller bounds the number of keys.
func (w *warningList) set(key, warning string) {
	w.mx.Lock()
	defer w.mx.Unlock()
	i := slices.IndexFunc(w.keyed, func(k keyedWarning) bool { return k.key == key })
	if i >= 0 {
		w.keyed[i].text = warning
	} else {
		w.keyed = append(w.keyed, keyedWarning{key: key, text: warning})
	}
	if w.path == "" || w.deferred != nil {
		return // The pending write takes the new text.
	}
	interval := w.writeInterval
	if interval == 0 {
		interval = warningWriteInterval
	}
	wait := time.Until(w.lastWrite.Add(interval))
	if wait <= 0 {
		w.write()
		return
	}
	w.deferred = time.AfterFunc(wait, func() {
		w.mx.Lock()
		defer w.mx.Unlock()
		w.deferred = nil
		w.write()
	})
}

// stop ends writing the file, also a pending write: the daemon removes it when it ends.
func (w *warningList) stop() {
	w.mx.Lock()
	defer w.mx.Unlock()
	w.stopped = true
	if w.deferred != nil {
		w.deferred.Stop()
		w.deferred = nil
	}
}

// write rewrites the file; w.mx must be held.
func (w *warningList) write() {
	if w.path == "" || w.stopped {
		return
	}
	if w.deferred != nil {
		w.deferred.Stop() // This write has the latest state.
		w.deferred = nil
	}
	w.lastWrite = time.Now()
	data, err := json.Marshal(w.listLocked())
	if err == nil {
		err = state.WriteFileAtomic(w.path, data, 0o600)
	}
	if err != nil && w.onError != nil {
		w.onError(fmt.Errorf("write %s: %w", w.path, err))
	}
}

// list returns the recorded warnings: those of add, then those of set.
func (w *warningList) list() []string {
	w.mx.Lock()
	defer w.mx.Unlock()
	return w.listLocked()
}

// listLocked implements list; w.mx must be held.
func (w *warningList) listLocked() []string {
	all := make([]string, 0, len(w.items)+len(w.keyed))
	all = append(all, w.items...)
	for _, k := range w.keyed {
		if k.text != "" { // Cleared.
			all = append(all, k.text)
		}
	}
	return all
}

// ReadWarnings returns the warnings the running daemon wrote to path (Spec.WarningsFile),
// none if the file does not exist. The warnings were written by the host daemon, not the
// guest.
func ReadWarnings(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var warnings []string
	err = json.Unmarshal(data, &warnings)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return warnings, nil
}

// helperStopTimeout bounds stopping the helpers when the daemon ends (stopHelpers).
const helperStopTimeout = 5 * time.Second

// helperExitGrace is how long an ended helper waits for the VM's own exit before it is
// reported as crashed.
const helperExitGrace = 2 * time.Second

// maxWarnings bounds the warnings of the host a daemon records (warningList.add).
const maxWarnings = 20

// waitForFile waits up to timeout for the helper to create path (its socket). It fails at
// once if the helper ends before (e.g. the network filter could not be installed; the
// reason is in the daemon log).
func (h *helper) waitForFile(path string, timeout time.Duration) error {
	return h.waitFor(path, false, timeout)
}

// waitForContent is waitForFile for a file that must also be written: pasta creates its
// PID file at the start, but writes it only once it configured the namespace.
func (h *helper) waitForContent(path string, timeout time.Duration) error {
	return h.waitFor(path, true, timeout)
}

// waitFor waits for path to exist and, with nonEmpty, to have content.
func (h *helper) waitFor(path string, nonEmpty bool, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		info, err := os.Stat(path)
		if err == nil && (!nonEmpty || info.Size() > 0) {
			return nil
		}
		select {
		case <-h.exited:
			status := "exited"
			if h.err != nil {
				status = h.err.Error()
			}
			return fmt.Errorf("ended before creating %s (%s), see the daemon log", path, status)
		default:
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not appear within %s", path, timeout)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// warningWriteInterval is the least time between two writes of the warnings file for
// warnings the guest can trigger (warningList.set).
const warningWriteInterval = time.Second
