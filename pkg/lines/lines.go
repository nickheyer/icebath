// Package lines splits streamed output into complete lines and reads lines from buffered streams.
package lines

import (
	"bufio"
	"bytes"
	"errors"
	"strings"
	"sync"
)

// Writer buffers incoming bytes and invokes emit for each complete line without trailing line endings, replacing invalid UTF-8.
type Writer struct {
	mu   sync.Mutex
	emit func(line string)
	rest []byte
}

// New returns a Writer that passes each complete line to emit.
func New(emit func(line string)) *Writer {
	return &Writer{emit: emit}
}

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rest = append(w.rest, p...)
	start := 0
	for {
		end := bytes.IndexByte(w.rest[start:], '\n')
		if end < 0 {
			break
		}
		w.emit(text(w.rest[start : start+end]))
		start += end + 1
	}
	w.rest = append(w.rest[:0], w.rest[start:]...)
	return len(p), nil
}

// WriteString writes s as bytes to w.
func (w *Writer) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

// Flush emits any remaining buffered bytes as a final line.
func (w *Writer) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.rest) > 0 {
		w.emit(text(w.rest))
		w.rest = w.rest[:0]
	}
}

// Next reads a line without its trailing newline. Lines longer than limit bytes are drained to the newline and returned as ("", true, err).
func Next(r *bufio.Reader, limit int) (line string, long bool, err error) {
	var read []byte
	for {
		chunk, failed := r.ReadSlice('\n')
		if !long {
			if read = append(read, chunk...); len(read) > limit {
				read, long = nil, true
			}
		}
		if !errors.Is(failed, bufio.ErrBufferFull) {
			return text(bytes.TrimSuffix(read, []byte("\n"))), long, failed
		}
	}
}

// text converts line bytes to valid UTF-8 and strips any trailing carriage return.
func text(line []byte) string {
	return strings.ToValidUTF8(strings.TrimSuffix(string(line), "\r"), "�")
}
