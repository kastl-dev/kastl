// Package logcap writes log files that never grow beyond a size limit. Once full, a file
// keeps its beginning (the boot of a VM, its first errors) and a rolling tail (the latest
// output), separated by a line that counts the bytes dropped in between. The logs of a VM
// lie in the host's runtime directory, usually a tmpfs in memory, and their content comes
// partly from the guest, which must not be able to fill it.
package logcap

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
)

// DefaultLimit is the size limit of the VM logs (daemon and console log).
const DefaultLimit = 16 << 20

// minLimit is the smallest limit Open accepts: head, marker and tail need room.
const minLimit = 4 << 10

// Writer appends to a log file of at most limit bytes. When a write would exceed the limit,
// the file is rewritten as its head (the first quarter of the limit, ending at a line
// break), a marker line and the newest half of the limit (starting at a line break),
// written to a temporary file and renamed over the log, so readers always see a complete
// file. Writes never fail: data that cannot be written is counted as dropped. It is safe
// for concurrent use.
type Writer struct {
	mu    sync.Mutex
	path  string
	limit int64
	file  *os.File
	size  int64
	// headEnd is where the marker starts, tailStart where the tail after it starts; both
	// -1 until the first trim.
	headEnd, tailStart int64
	// dropped counts the bytes dropped so far (trimmed or failed writes).
	dropped int64
	// onReopen is called with the new file after a trim replaced it.
	onReopen func(*os.File)
	closed   bool
}

// Open opens (or creates, mode 0600) the log file path for appending; its current content
// counts towards limit. It does not follow a symlink at path.
func Open(path string, limit int64) (*Writer, error) {
	if limit < minLimit {
		return nil, fmt.Errorf("log limit %d below %d bytes", limit, minLimit)
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log %s: %w", path, err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close() // Unused.
		return nil, fmt.Errorf("stat log %s: %w", path, err)
	}
	return &Writer{path: path, limit: limit, file: file, size: info.Size(), headEnd: -1, tailStart: -1}, nil
}

// OnReopen sets a function called with the current file and, after every trim, with the
// one that replaced it (e.g. to point the Go runtime's crash output at the log).
func (w *Writer) OnReopen(fn func(*os.File)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onReopen = fn
	if fn != nil && !w.closed {
		fn(w.file)
	}
}

// Dropped returns the number of bytes dropped so far.
func (w *Writer) Dropped() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.dropped
}

// Write appends p, trimming the file first if it would exceed the limit. It always
// reports len(p) written unless the writer is closed: a log must not stop its source.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	if w.size+int64(len(p)) > w.limit {
		w.trim(p)
		return len(p), nil
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	if err != nil {
		w.dropped += int64(len(p) - n)
	}
	return len(p), nil
}

// trim rewrites the file as head, marker and the newest part of the old tail plus p. On
// any error p is dropped and the file stays as it is.
func (w *Writer) trim(p []byte) {
	content, err := w.read()
	if err != nil {
		w.dropped += int64(len(p))
		return
	}
	if int64(len(content)) != w.size {
		// Changed by someone else (e.g. emptied by the user): the head and marker found
		// before may be gone, so start over from what is there.
		w.size = int64(len(content))
		w.headEnd, w.tailStart = -1, -1
		if w.size+int64(len(p)) <= w.limit {
			n, err := w.file.Write(p)
			w.size += int64(n)
			if err != nil {
				w.dropped += int64(len(p) - n)
			}
			return
		}
	}
	headEnd, tailStart := w.headEnd, w.tailStart
	if headEnd < 0 {
		headEnd = headLength(content, w.limit/4)
		tailStart = headEnd
	}

	tail := append(content[tailStart:len(content):len(content)], p...)
	keep := tailToKeep(tail, w.limit/2)
	dropped := w.dropped + int64(len(tail)-len(keep))
	size := fmt.Sprintf("%d MiB", w.limit>>20)
	if w.limit < 1<<20 {
		size = fmt.Sprintf("%d bytes", w.limit)
	}
	marker := fmt.Appendf(nil, "… %d bytes dropped (log limited to %s) …\n", dropped, size)
	if headEnd > 0 && content[headEnd-1] != '\n' {
		marker = append([]byte{'\n'}, marker...) // The marker gets a line of its own.
	}

	next := make([]byte, 0, int(headEnd)+len(marker)+len(keep))
	next = append(next, content[:headEnd]...)
	next = append(next, marker...)
	next = append(next, keep...)
	file, err := w.replace(next)
	switch {
	case err == nil:
		_ = w.file.Close() // Replaced; nothing buffered.
		w.file = file
		if w.onReopen != nil {
			w.onReopen(file)
		}
	default:
		// No room for a second copy (a full tmpfs): rewrite the file itself, which needs
		// none; a reader may see it half-written meanwhile.
		err = w.rewriteInPlace(next)
		if err != nil {
			w.dropped += int64(len(p))
			return
		}
	}
	w.size = int64(len(next))
	w.headEnd, w.tailStart = headEnd, headEnd+int64(len(marker))
	w.dropped = dropped
}

// read returns the current content of the log file.
func (w *Writer) read() ([]byte, error) {
	info, err := w.file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat log %s: %w", w.path, err)
	}
	content := make([]byte, info.Size())
	n, err := w.file.ReadAt(content, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read log %s: %w", w.path, err)
	}
	return content[:n], nil
}

// rewriteInPlace replaces the content of the open log file with content, which must not
// be longer than the file. It writes through a descriptor of its own: the writer's
// appends, and Go refuses WriteAt on a file opened with O_APPEND.
func (w *Writer) rewriteInPlace(content []byte) error {
	file, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", w.file.Fd()), os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("reopen log %s: %w", w.path, err)
	}
	_, err = file.WriteAt(content, 0)
	if err == nil {
		err = file.Truncate(int64(len(content)))
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("rewrite log %s: %w", w.path, err)
	}
	return nil
}

// replace writes content to a new file and renames it over the log. The returned file is
// open for appending.
func (w *Writer) replace(content []byte) (*os.File, error) {
	tmp := w.path + ".tmp"
	err := os.Remove(tmp)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale %s: %w", tmp, err)
	}
	file, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", tmp, err)
	}
	_, err = file.Write(content)
	if err == nil {
		err = os.Rename(tmp, w.path)
	}
	if err != nil {
		_ = file.Close()   // Failed anyway.
		_ = os.Remove(tmp) // Best effort.
		return nil, fmt.Errorf("replace log %s: %w", w.path, err)
	}
	return file, nil
}

// Close closes the log file. Later writes fail with os.ErrClosed.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	err := w.file.Close()
	if err != nil {
		return fmt.Errorf("close log %s: %w", w.path, err)
	}
	return nil
}

// headLength returns the length of the head kept of content: at most limit bytes, ending
// after a line break if there is one.
func headLength(content []byte, limit int64) int64 {
	head := content[:min(int64(len(content)), limit)]
	if int64(len(content)) <= limit {
		return int64(len(head))
	}
	i := bytes.LastIndexByte(head, '\n')
	if i < 0 {
		return int64(len(head))
	}
	return int64(i + 1)
}

// tailToKeep returns the end of tail kept: at most limit bytes, starting after a line
// break if there is one (a partial first line would be misleading).
func tailToKeep(tail []byte, limit int64) []byte {
	if int64(len(tail)) <= limit {
		return tail
	}
	keep := tail[int64(len(tail))-limit:]
	i := bytes.IndexByte(keep, '\n')
	if i >= 0 && i+1 < len(keep) {
		return keep[i+1:]
	}
	return keep
}
