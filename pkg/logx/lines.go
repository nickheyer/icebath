package logx

import (
	"bytes"
	"io"
	"strings"
	"sync"
)

// lineMost is the maximum buffered line length before flushing a partial line.
const lineMost = 64 << 10

// LineWriter splits output into complete lines, applies rewrite to each line, and forwards to next without propagating write errors.
type LineWriter struct {
	next    io.Writer
	rewrite func(line string) string

	mu sync.Mutex
	// Trailing bytes after the last newline.
	rest []byte
}

// Lines returns a LineWriter that transforms each line with rewrite before writing to next.
func Lines(next io.Writer, rewrite func(line string) string) *LineWriter {
	return &LineWriter{next: next, rewrite: rewrite}
}

func (w *LineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rest = append(w.rest, p...)
	var out bytes.Buffer
	taken := 0
	for {
		at := bytes.IndexByte(w.rest[taken:], '\n')
		if at < 0 {
			break
		}
		w.line(&out, w.rest[taken:taken+at])
		taken += at + 1
	}
	if len(w.rest)-taken >= lineMost {
		w.line(&out, w.rest[taken:])
		taken = len(w.rest)
	}
	w.rest = append(w.rest[:0], w.rest[taken:]...)
	if out.Len() > 0 {
		w.next.Write(out.Bytes())
	}
	return len(p), nil
}

// line transforms a single line via rewrite and writes it with a trailing newline to out.
func (w *LineWriter) line(out *bytes.Buffer, line []byte) {
	out.WriteString(strings.TrimSuffix(w.rewrite(strings.TrimSuffix(string(line), "\r")), "\n"))
	out.WriteByte('\n')
}

// Flush writes any remaining buffered bytes as a line.
func (w *LineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.rest) == 0 {
		return
	}
	var out bytes.Buffer
	w.line(&out, w.rest)
	w.rest = w.rest[:0]
	w.next.Write(out.Bytes())
}

// Close flushes remaining bytes and closes next if it implements io.Closer.
func (w *LineWriter) Close() error {
	w.Flush()
	if closer, ok := w.next.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}
