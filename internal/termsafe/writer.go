package termsafe

import (
	"bytes"
	"io"
	"sync"
)

// maxLineLength bounds the bytes a Writer buffers for one line. Longer lines are
// written in pieces, so a stream without newlines cannot grow memory without limit.
const maxLineLength = 64 * 1024

// Writer neutralizes untrusted output streamed to a terminal, such as the output of
// commands running in the VM. It writes complete lines, each passed through String
// (tabs kept, newlines kept as line ends); a trailing partial line is written by Close.
// It is safe for concurrent use.
type Writer struct {
	mx  sync.Mutex
	out io.Writer
	buf []byte
}

// NewWriter returns a Writer that writes the neutralized stream to out.
func NewWriter(out io.Writer) *Writer {
	return &Writer{out: out}
}

// Write buffers p and writes every completed line. It always reports len(p) bytes
// consumed unless writing to the underlying writer fails.
func (w *Writer) Write(p []byte) (int, error) {
	w.mx.Lock()
	defer w.mx.Unlock()

	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		err := w.writeLine(w.buf[:i], true)
		w.buf = w.buf[i+1:]
		if err != nil {
			return 0, err
		}
	}
	for len(w.buf) >= maxLineLength {
		err := w.writeLine(w.buf[:maxLineLength], false)
		w.buf = w.buf[maxLineLength:]
		if err != nil {
			return 0, err
		}
	}
	// Do not keep a large backing array alive for a short remainder.
	w.buf = append([]byte(nil), w.buf...)
	return len(p), nil
}

// Close writes a trailing partial line, terminated with a newline.
func (w *Writer) Close() error {
	w.mx.Lock()
	defer w.mx.Unlock()

	if len(w.buf) == 0 {
		return nil
	}
	err := w.writeLine(w.buf, true)
	w.buf = nil
	return err
}

// writeLine writes one neutralized line. A CR directly before the newline is dropped
// (CRLF line ends), any other CR becomes visible.
func (w *Writer) writeLine(line []byte, newline bool) error {
	if newline {
		line = bytes.TrimSuffix(line, []byte{'\r'})
	}
	s := String(string(line))
	if newline {
		s += "\n"
	}
	_, err := io.WriteString(w.out, s)
	return err
}
