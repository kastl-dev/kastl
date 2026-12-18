package tui

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

const (
	// hostKey is the job and output key of host-wide actions (prune). VM names are never empty.
	hostKey = ""
	// maxOutputLines and maxOutputBytes bound the kept output per VM.
	maxOutputLines = 2000
	maxOutputBytes = 1 << 20
	// maxJobLineBytes is the longest job output line read (and the most cells of a line
	// kept); the rest of a longer line is dropped and marked with lineCutNote.
	maxJobLineBytes = 4 << 10
	// maxOutputLineBytes is the longest line stored in an output; neutralizing control
	// bytes of a line of maxJobLineBytes can make it longer.
	maxOutputLineBytes = 4 * maxJobLineBytes
	// lineCutNote marks a line that was cut.
	lineCutNote = " … (line cut)"
	// logTailBytes is how much of a log file is read for the output panel.
	logTailBytes = 64 << 10
	// cancelKillDelay is how long a cancelled job may take to exit after SIGINT before its
	// process group gets SIGKILL.
	cancelKillDelay = 10 * time.Second
	// cancelStartKillDelay replaces cancelKillDelay for start: interrupted while the VM boots,
	// kastl start stops the VM again and waits up to 60s for the daemon (a booting guest
	// ignores the power button for 30s).
	cancelStartKillDelay = 75 * time.Second
)

// job is a background command whose output streams into an output buffer.
type job struct {
	// name is shown to the user, e.g. "start proj".
	name   string
	action string
	ch     chan tea.Msg
	// after runs when the job succeeded.
	after func() tea.Cmd
	// pgid is the process group of the job: its command and everything that command started,
	// except detached processes like the VM daemon (own session or systemd unit).
	pgid int
	// exited is set once the job's process was reaped (its process group may be reused).
	exited *atomic.Bool
	// cancelled is set once the user cancelled the job.
	cancelled bool
}

// cancelable reports whether a running job of action may be cancelled. Interrupting
// destroy, recreate or prune could leave a half-removed VM, and stop and restart are
// finished by the VM daemon anyway.
func cancelable(action string) bool {
	switch action {
	case ActionStart, ActionBuild, ActionFetch, ActionPush, ActionPushSwitch, ActionZed:
		return true
	}
	return false
}

// output is the scrollable job output of one VM or the host.
type output struct {
	lines []string
	// bytes is the total length of lines (bounded by maxOutputBytes).
	bytes int
	off   int
	// follow keeps the view at the end while new lines arrive.
	follow bool
	// wrapped caches lines wrapped to wrapWidth (one entry per line, maybe fewer than
	// lines: the rest is wrapped on the next use), so a render only wraps new lines.
	wrapped   [][]string
	wrapWidth int
}

// rows returns the lines wrapped to width, see wrapLine. Only lines not wrapped for this
// width before are wrapped; the stored lines never change.
func (out *output) rows(width int) []string {
	if width != out.wrapWidth {
		out.wrapped, out.wrapWidth = nil, width
	}
	for i := len(out.wrapped); i < len(out.lines); i++ {
		out.wrapped = append(out.wrapped, wrapLine(out.lines[i], width))
	}
	n := 0
	for _, rows := range out.wrapped {
		n += len(rows)
	}
	flat := make([]string, 0, n)
	for _, rows := range out.wrapped {
		flat = append(flat, rows...)
	}
	return flat
}

// add appends a line, cutting it to a bounded size, and drops the oldest lines beyond
// maxOutputLines or maxOutputBytes (the newest line is always kept).
func (out *output) add(line string) {
	if len(line) > maxOutputLineBytes {
		// Neutralized job output can grow a lot (placeholders for control bytes).
		line = ansi.Truncate(line, maxJobLineBytes, lineCutNote)
	}
	out.lines = append(out.lines, line)
	out.bytes += len(line)
	drop := 0
	for len(out.lines)-drop > 1 && (len(out.lines)-drop > maxOutputLines || out.bytes > maxOutputBytes) {
		out.bytes -= len(out.lines[drop])
		drop++
	}
	if drop > 0 {
		out.lines = out.lines[drop:]
		out.wrapped = out.wrapped[min(drop, len(out.wrapped)):]
	}
}

// progressLabel describes a running job in the VM list.
func progressLabel(action string) string {
	switch action {
	case ActionStart:
		return "starting…"
	case ActionStop:
		return "stopping…"
	case ActionRestart:
		return "restarting…"
	case ActionDestroy:
		return "destroying…"
	case ActionRecreate:
		return "recreating…"
	case ActionBuild:
		return "building…"
	case ActionFetch:
		return "fetching…"
	case ActionPush, ActionPushSwitch:
		return "pushing…"
	case ActionZed:
		return "opening Zed…"
	case ActionMount:
		return "mounting…"
	case ActionUnmount:
		return "unmounting…"
	default:
		return action + "…"
	}
}

// busy reports whether a job with key runs and then explains it in the status.
func (o *Overview) busy(key string) bool {
	if o.merging[key] {
		o.setStatus("wait for the merge of " + key + " to finish")
		return true
	}
	j := o.jobs[key]
	if j == nil {
		return false
	}
	if cancelable(j.action) && !j.cancelled {
		o.setStatus("wait for " + j.name + " to finish (a: cancel it)")
	} else {
		o.setStatus("wait for " + j.name + " to finish")
	}
	return true
}

// signalJob sends sig to the process group of job j.
func signalJob(j *job, sig syscall.Signal) error {
	if j.pgid <= 0 {
		return fmt.Errorf("%s has no process group", j.name)
	}
	err := syscall.Kill(-j.pgid, sig)
	if err != nil && !errors.Is(err, syscall.ESRCH) { // ESRCH: everything exited already.
		return fmt.Errorf("signal %s: %w", j.name, err)
	}
	return nil
}

// cancelJob interrupts the job under key like Ctrl-C in a terminal: SIGINT to its process
// group, so the kastl command cancels its context and cleans up, and git, ssh or podman
// started by it stop too. If the job is still running after killDelay, killJobMsg
// escalates to SIGKILL.
func (o *Overview) cancelJob(key string) tea.Cmd {
	j := o.jobs[key]
	if j == nil {
		o.setStatus("nothing to cancel")
		return nil
	}
	if !cancelable(j.action) {
		o.setStatus(j.name + " cannot be cancelled")
		return nil
	}
	if j.cancelled {
		o.setStatus(j.name + " is being cancelled")
		return nil
	}
	err := signalJob(j, syscall.SIGINT)
	if err != nil {
		o.setStatus(termsafe.Line(err.Error()))
		return nil
	}
	j.cancelled = true
	o.setStatus("cancelling " + j.name + "…")
	o.appendOutput(key, lipgloss.NewStyle().Foreground(o.pal.warn).Render("cancelling "+j.name+"…"))
	// The SIGKILL comes from a timer, not from a message: while a shell or the editor
	// suspends the UI, it handles no messages. The message only reports it.
	time.AfterFunc(killDelay(j.action), func() {
		if j.exited == nil || !j.exited.Load() {
			_ = signalJob(j, syscall.SIGKILL) // Reported by killJobMsg; ESRCH: exited meanwhile.
		}
	})
	return tea.Tick(killDelay(j.action), func(time.Time) tea.Msg { return killJobMsg{key: key, job: j} })
}

// killJob kills the process group of a cancelled job that did not exit in time. It does
// nothing if the job finished meanwhile (another job may run under the same key by now).
func (o *Overview) killJob(key string, j *job) {
	if o.jobs[key] != j || (j.exited != nil && j.exited.Load()) {
		return
	}
	err := signalJob(j, syscall.SIGKILL)
	if err != nil {
		o.appendOutput(key, "error: "+termsafe.Line(err.Error()))
		return
	}
	o.appendOutput(key, lipgloss.NewStyle().Foreground(o.pal.warn).Render(
		fmt.Sprintf("%s did not stop within %s: killed", j.name, killDelay(j.action))))
}

// startJob starts the backend command of an action under key, see runJob.
func (o *Overview) startJob(key, action string, vm *inventory.VM, after func() tea.Cmd) tea.Cmd {
	if o.busy(key) {
		return nil
	}
	cmd, err := o.backend.Command(action, vm)
	if err != nil {
		o.setStatus(termsafe.Line(err.Error()))
		return nil
	}
	name := action
	if vm != nil {
		name += " " + vm.Name
	}
	return o.runJob(key, action, name, cmd, after)
}

// runJob runs cmd under key and streams its output into the key's output buffer.
// Jobs with different keys run concurrently; the caller ensures that key is not busy.
func (o *Overview) runJob(key, action, name string, cmd *exec.Cmd, after func() tea.Cmd) tea.Cmd {
	if key == hostKey {
		o.showHost = true
	}
	o.mode = outputJob
	o.outputFor(key).follow = true
	o.appendOutput(key, "")
	o.appendOutput(key, lipgloss.NewStyle().Foreground(o.pal.busy).Render("$ kastl "+name))

	exited := &atomic.Bool{}
	ch, err := runStreaming(cmd, exited)
	if err != nil {
		o.appendOutput(key, "error: "+termsafe.Line(err.Error()))
		return nil
	}
	// runStreaming makes the command the leader of its process group.
	o.jobs[key] = &job{name: name, action: action, ch: ch, after: after, pgid: cmd.Process.Pid, exited: exited}
	if o.quitting {
		// The user went on working: quitting when the cancelled jobs end would cut this
		// job off (SIGPIPE on its output), and a later q must ask again.
		o.quitting = false
		o.setStatus("quitting aborted: " + name + " started")
	}
	if changesReview(action) {
		o.dropPendingReview(key)
	}
	return o.waitJob(key)
}

// finishGitPush shows the output and result of a git push (startGitPush) in [3].
func (o *Overview) finishGitPush(msg gitPushDoneMsg) tea.Cmd {
	o.mode = outputJob
	o.outputFor(msg.key).follow = true
	o.appendOutput(msg.key, "")
	o.appendOutput(msg.key, lipgloss.NewStyle().Foreground(o.pal.accent).Render(msg.title))
	for _, line := range msg.output {
		o.appendOutput(msg.key, termsafe.Line(line))
	}
	if msg.err != nil {
		o.setStatus(msg.name + " failed")
		o.appendOutput(msg.key, lipgloss.NewStyle().Foreground(o.pal.warn).Render("✗ "+msg.name+": "+termsafe.Line(msg.err.Error())))
	} else {
		o.appendOutput(msg.key, lipgloss.NewStyle().Foreground(o.pal.ok).Render("✓ "+msg.name))
	}
	return o.scan()
}

// runStreaming starts cmd and returns a channel of output lines followed by exactly one
// jobDoneMsg. The jobDoneMsg is sent only after all lines, so no output is lost and the
// consumer can stop reading after it without leaking a goroutine.
// The command leads a new session, and with it its own process group, so cancelJob can
// signal it together with everything it started. Without a controlling terminal nothing
// in the job can open /dev/tty: a prompt fails instead of drawing over the UI, or of
// stopping the job forever with SIGTTIN (a background process group reading the terminal).
func runStreaming(cmd *exec.Cmd, exited *atomic.Bool) (chan tea.Msg, error) {
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr, cmd.Stdin = pw, pw, nil
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
	err := cmd.Start()
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", cmd.Path, err)
	}

	// The lines go through a queue that never blocks the reader: while the UI is suspended
	// (shell, editor) it handles no messages, and a full channel would block the job on
	// its next write. Only the newest maxOutputLines are kept, as many as the panel shows.
	queue := newLineQueue(maxOutputLines)
	ch := make(chan tea.Msg, 64)
	go func() {
		err := readLines(pr, maxJobLineBytes, queue.push)
		if err != nil {
			queue.push(fmt.Sprintf("(further output not shown: %v)", err))
		}
		// Keep draining after a read error: otherwise the process blocks writing its output
		// and cmd.Wait never returns.
		_, _ = io.Copy(io.Discard, pr) // Errors only end the drain; the job result is reported by Wait.
		queue.close()
	}()
	var waitErr error
	waited := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		if exited != nil {
			exited.Store(true)
		}
		_ = pw.Close() // Ends the scanner and the drain; closing a pipe writer never fails.
		close(waited)
	}()
	go func() {
		for {
			line, ok := queue.pop()
			if !ok {
				break
			}
			ch <- jobLineMsg{line: line}
		}
		<-waited
		ch <- jobDoneMsg{err: waitErr}
	}()
	return ch, nil
}

// readLines reads r line by line until EOF and passes each line (without "\n" and a
// trailing "\r") to push. Lines longer than limit bytes are cut to limit bytes, marked
// with lineCutNote, and reading goes on with the next line: an overlong line (a progress
// bar without newlines, a binary dump) neither stops the output nor fills the memory.
func readLines(r io.Reader, limit int, push func(string)) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var (
		line []byte
		cut  bool
	)
	emit := func() {
		text := strings.TrimSuffix(string(line), "\r")
		if cut {
			text += lineCutNote
		}
		push(text)
		line, cut = line[:0], false
	}
	for {
		chunk, err := br.ReadSlice('\n')
		complete := len(chunk) > 0 && chunk[len(chunk)-1] == '\n'
		if complete {
			chunk = chunk[:len(chunk)-1]
		}
		if room := limit - len(line); len(chunk) > room {
			chunk, cut = chunk[:max(room, 0)], true
		}
		line = append(line, chunk...)
		switch {
		case complete:
			emit()
		case errors.Is(err, bufio.ErrBufferFull):
			continue // The rest of the line follows.
		case err != nil:
			if len(line) > 0 || cut {
				emit() // Last line without "\n".
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read output: %w", err)
		}
	}
}

// lineQueue is an unbounded-in-time, bounded-in-size FIFO of output lines: push never
// blocks; beyond max lines the oldest are dropped.
type lineQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	lines  []string
	max    int
	closed bool
}

// newLineQueue returns an empty queue keeping at most max lines.
func newLineQueue(max int) *lineQueue {
	q := &lineQueue{max: max}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// push appends a line, dropping the oldest if the queue is full.
func (q *lineQueue) push(line string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.lines) >= q.max {
		q.lines = q.lines[1:]
	}
	q.lines = append(q.lines, line)
	q.cond.Signal()
}

// close marks the end of the lines; pop returns the remaining ones, then false.
func (q *lineQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.cond.Broadcast()
}

// pop returns the oldest line, waiting for one; false once the queue is closed and empty.
func (q *lineQueue) pop() (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.lines) == 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.lines) == 0 {
		return "", false
	}
	line := q.lines[0]
	q.lines = q.lines[1:]
	return line, true
}

// waitJob waits for the next message of the job with the given key and tags it with the key.
func (o *Overview) waitJob(key string) tea.Cmd {
	j := o.jobs[key]
	if j == nil {
		return nil
	}
	ch := j.ch
	return func() tea.Msg {
		switch msg := (<-ch).(type) {
		case jobLineMsg:
			msg.key = key
			return msg
		case jobDoneMsg:
			msg.key = key
			return msg
		default:
			return msg
		}
	}
}

// finishJob reports the job result and runs the follow-up action on success.
func (o *Overview) finishJob(key string, err error) tea.Cmd {
	j := o.jobs[key]
	if j == nil {
		return nil
	}
	delete(o.jobs, key)
	if o.cancel != nil && o.cancel.job == j {
		o.cancel = nil // Nothing left to cancel.
	}

	if j.cancelled {
		// Whatever the exit status: the follow-up action is skipped.
		o.setStatus(j.name + " cancelled")
		o.appendOutput(key, lipgloss.NewStyle().Foreground(o.pal.warn).Render("✗ "+j.name+": cancelled"))
		return o.scan()
	}
	if err != nil {
		o.setStatus(j.name + " failed")
		o.appendOutput(key, lipgloss.NewStyle().Foreground(o.pal.warn).Render("✗ "+j.name+": "+termsafe.Line(err.Error())))
		return o.scan()
	}
	o.appendOutput(key, lipgloss.NewStyle().Foreground(o.pal.ok).Render("✓ "+j.name))
	cmds := []tea.Cmd{o.scan()}
	if j.after != nil {
		cmds = append(cmds, j.after())
	}
	return tea.Batch(cmds...)
}

// outputKey returns the key of the output shown in panel [3].
func (o *Overview) outputKey() string {
	vm, ok := o.selected()
	if o.showHost || !ok {
		return hostKey
	}
	return vm.Name
}

// outputFor returns the output buffer of key, creating it if needed.
func (o *Overview) outputFor(key string) *output {
	out := o.outputs[key]
	if out == nil {
		out = &output{follow: true}
		o.outputs[key] = out
	}
	return out
}

// appendOutput adds a line to the output of key.
func (o *Overview) appendOutput(key, line string) {
	o.outputFor(key).add(line)
}

// loadLog shows the end of the selected VM's daemon or console log (after the selection or
// the output mode changed).
func (o *Overview) loadLog() {
	o.logBack = 0
	o.reloadLog()
}

// reloadLog replaces the log lines with the tail of the selected VM's daemon or console
// log, keeping the position the user scrolled to (counted from the end).
func (o *Overview) reloadLog() {
	if o.mode == outputJob {
		return
	}
	vm, ok := o.selected()
	if !ok {
		return
	}
	files := map[outputMode]string{
		outputDaemonLog: vm.Paths.DaemonLog(), outputConsoleLog: vm.Paths.ConsoleLog(),
		outputPrevDaemonLog: vm.Paths.PreviousDaemonLog(), outputPrevConsoleLog: vm.Paths.PreviousConsoleLog(),
	}
	file := files[o.mode]
	o.logLines = tailLines(file)
	o.logOff = max(len(o.wrapOutput(o.logLines))-o.outputHeight()-o.logBack, 0)
}

// tailLines returns the sanitized last lines of a file (guest console output is untrusted).
func tailLines(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return []string{"(no log: " + termsafe.Line(err.Error()) + ")"}
	}
	defer func() {
		_ = f.Close() // Read-only file.
	}()

	info, err := f.Stat()
	if err != nil {
		return nil
	}
	start := max(info.Size()-logTailBytes, 0)
	_, err = f.Seek(start, io.SeekStart)
	if err != nil {
		return nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if start > 0 && len(lines) > 0 {
		lines = lines[1:] // First line is probably partial.
	}
	for i := range lines {
		lines[i] = termsafe.Line(strings.TrimRight(lines[i], "\r"))
	}
	return lines
}

// scrollOutput scrolls the output panel (in wrapped lines, see wrapOutput).
func (o *Overview) scrollOutput(delta int) {
	height := o.outputHeight()
	if o.mode == outputJob {
		out := o.outputFor(o.outputKey())
		count := len(out.rows(o.outputWidth()))
		if out.follow {
			out.off = max(count-height, 0) // Start from what is shown.
		}
		out.off = max(min(out.off+delta, count-height), 0)
		out.follow = out.off >= count-height
		return
	}
	count := len(o.wrapOutput(o.logLines))
	o.logOff = max(min(o.logOff+delta, count-height), 0)
	o.logBack = max(count-height-o.logOff, 0)
}

// visibleOutput returns the lines of the current output mode, wrapped to the panel width, and
// the scroll offset. It changes no output or offset (only the wrap cache, see output.rows),
// so it is safe to use while rendering.
func (o *Overview) visibleOutput() ([]string, int) {
	// The height of [3] changes with the content of [2], so offsets stored for an older
	// height are clamped here, and a followed output always ends at its last line.
	height := o.outputHeight()
	if o.mode != outputJob {
		lines := o.wrapOutput(o.logLines)
		return lines, min(o.logOff, max(len(lines)-height, 0))
	}
	out := o.outputs[o.outputKey()]
	if out == nil {
		return nil, 0
	}
	lines := out.rows(o.outputWidth())
	last := max(len(lines)-height, 0)
	if out.follow {
		return lines, last
	}
	return lines, min(out.off, last)
}

// outputWidth is the text width of panel [3]: without its borders and the indent.
func (o *Overview) outputWidth() int {
	return max(o.layout().output.w-3, 10)
}

// wrapOutput breaks lines wider than panel [3] into several, so long messages (an error with
// its hint) are not cut off. Offsets in the output count these wrapped lines.
func (o *Overview) wrapOutput(lines []string) []string {
	width := o.outputWidth()
	wrapped := make([]string, 0, len(lines))
	for _, line := range lines {
		wrapped = append(wrapped, wrapLine(line, width)...)
	}
	return wrapped
}

// wrapLine breaks a line wider than width cells into several.
func wrapLine(line string, width int) []string {
	if ansi.StringWidth(line) <= width {
		return []string{line}
	}
	return strings.Split(ansi.Wrap(line, width, " "), "\n")
}

// killDelay returns how long a cancelled job of action may take to exit before SIGKILL.
func killDelay(action string) time.Duration {
	if action == ActionStart {
		return cancelStartKillDelay
	}
	return cancelKillDelay
}

// outputText returns the content of panel [3] as plain text for the clipboard: the whole
// output or log tail (not only the visible part), unwrapped, without colors. The lines
// were neutralized when they were stored; they are again after removing the styles, so
// a paste can never carry control sequences (e.g. ending a bracketed paste).
func (o *Overview) outputText() string {
	lines := o.logLines
	if o.mode == outputJob {
		lines = nil
		if out := o.outputs[o.outputKey()]; out != nil {
			lines = out.lines
		}
	}
	plain := make([]string, 0, len(lines))
	for _, line := range lines {
		plain = append(plain, termsafe.Line(ansi.Strip(line)))
	}
	return strings.TrimSpace(strings.Join(plain, "\n"))
}

// copyOutput copies the content of panel [3] to the clipboard through the terminal (OSC 52).
// Whether it arrives depends on the terminal; kastl cannot tell.
func (o *Overview) copyOutput() tea.Cmd {
	text := o.outputText()
	if text == "" {
		o.setStatus("[3] is empty, nothing to copy")
		return nil
	}
	o.setStatus(fmt.Sprintf("copied %d line(s) of [3] (OSC 52, needs terminal support)", strings.Count(text, "\n")+1))
	return tea.SetClipboard(text)
}
