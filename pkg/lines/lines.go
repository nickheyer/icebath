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

// NextBytes reads a raw line without its trailing newline and without altering invalid UTF-8 bytes.
// Lines longer than limit bytes (excluding trailing \r\n or \n) are drained to the newline and returned as (nil, true, err).
// A line terminated by '\n' returns err == nil, while a partial line cut off by EOF or a read error returns a non-nil err.
func NextBytes(r *bufio.Reader, limit int) (line []byte, long bool, err error) {
	if limit < 0 {
		long = true
	}
	var read []byte
	for {
		chunk, failed := r.ReadSlice('\n')
		if !errors.Is(failed, bufio.ErrBufferFull) {
			if !long {
				read = append(read, chunk...)
				read = bytes.TrimSuffix(read, []byte("\n"))
				read = bytes.TrimSuffix(read, []byte("\r"))
				if len(read) > limit {
					return nil, true, failed
				}
				return read, false, failed
			}
			return nil, true, failed
		}
		if !long {
			read = append(read, chunk...)
			// Allow one extra trailing '\r' byte across a buffer split in case the next byte is '\n'.
			if len(read) > limit+1 || (len(read) == limit+1 && read[len(read)-1] != '\r') {
				read, long = nil, true
			}
		}
	}
}

// Next reads a line without its trailing newline. Lines longer than limit bytes (excluding trailing \r\n or \n) are drained to the newline and
// returned as ("", true, err).
func Next(r *bufio.Reader, limit int) (line string, long bool, err error) {
	raw, long, err := NextBytes(r, limit)
	if long {
		return "", true, err
	}
	return text(raw), false, err
}

// text converts line bytes to valid UTF-8 and strips any trailing carriage return.
func text(line []byte) string {
	return strings.ToValidUTF8(strings.TrimSuffix(string(line), "\r"), "�")
}
