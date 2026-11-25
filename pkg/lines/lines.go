// Package lines splits what is written into whole lines as each one completes, such as the output of a program streamed as it runs, and
// reads a stream a line at a time
package lines

import (
	"bufio"
	"bytes"
	"errors"
	"strings"
	"sync"
)

// Writer handing on each whole line written to it without its line end, a line cut across writes held until it completes and bytes that
// are no text replaced. One writer keeps the rest of one stream, so each stream has its own
type Writer struct {
	mu   sync.Mutex
	emit func(line string)
	rest []byte
}

// Writer handing each line to emit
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

// Writes text, as a stream handing on pieces of text rather than bytes does
func (w *Writer) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

// Hands on what is left past the last line end as a line of its own, once the stream ended
func (w *Writer) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.rest) > 0 {
		w.emit(text(w.rest))
		w.rest = w.rest[:0]
	}
}

// Reads the next line off the reader as text without its line end, however long the line is. A line of more than limit bytes is read
// past to its end and comes back empty with long set, so what follows a stream of lines never stops at one and never leaves what
// writes them waiting on a full pipe. The error is the reader's, io.EOF once the stream ended, and what stood before it with no line
// end is the line it comes with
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

// Line as text, a carriage return before its end dropped
func text(line []byte) string {
	return strings.ToValidUTF8(strings.TrimSuffix(string(line), "\r"), "�")
}
