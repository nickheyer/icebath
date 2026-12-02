package logx

import (
	"bytes"
	"io"
	"strings"
	"sync"
)

// Most bytes of a line held while its end has not come, past which what came is written as a line of its own
const lineMost = 64 << 10

// What a program writes to its standard output or error, written on as whole lines, each put through rewrite: a secret is masked whole
// rather than in the halves two writes split it into, and the lines of several programs writing one log never mix. A failure to write on
// is never the program's: the file keeps why it failed
type LineWriter struct {
	next    io.Writer
	rewrite func(line string) string

	mu sync.Mutex
	// What came after the last line break
	rest []byte
}

// Writer of the lines a program writes to next, each through rewrite, which gets a line without its line break and may return several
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

// Puts one line through rewrite into out, with its line break
func (w *LineWriter) line(out *bytes.Buffer, line []byte) {
	out.WriteString(strings.TrimSuffix(w.rewrite(strings.TrimSuffix(string(line), "\r")), "\n"))
	out.WriteByte('\n')
}

// Writes what came after the last line break as a line of its own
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

// Writes what is left as a line, and closes next when it closes
func (w *LineWriter) Close() error {
	w.Flush()
	if closer, ok := w.next.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}
