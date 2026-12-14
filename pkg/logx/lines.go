package logx

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"unicode/utf8"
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
	for len(w.rest)-taken >= lineMost {
		cut := utf8SafeCut(w.rest[taken : taken+lineMost])
		w.line(&out, w.rest[taken:taken+cut])
		taken += cut
	}
	w.rest = append(w.rest[:0], w.rest[taken:]...)
	if out.Len() > 0 {
		w.next.Write(out.Bytes())
	}
	return len(p), nil
}

// utf8SafeCut returns a cut length in chunk that avoids splitting an incomplete multi-byte UTF-8 rune at the end of chunk.
func utf8SafeCut(chunk []byte) int {
	n := len(chunk)
	for back := 1; back < utf8.UTFMax && back < n; back++ {
		idx := n - back
		b := chunk[idx]
		if !utf8.RuneStart(b) {
			continue
		}
		if b < utf8.RuneSelf || utf8.FullRune(chunk[idx:]) {
			return n
		}
		// Back off only when b is a valid multi-byte UTF-8 lead byte followed solely by continuation bytes.
		if b >= 0xc2 && b <= 0xf4 {
			validPrefix := true
			for _, c := range chunk[idx+1:] {
				if c < 0x80 || c > 0xbf {
					validPrefix = false
					break
				}
			}
			if validPrefix {
				return idx
			}
		}
		return n
	}
	return n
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
