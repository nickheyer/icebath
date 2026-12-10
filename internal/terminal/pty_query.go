package terminal

import (
	"bytes"
	"fmt"
	"runtime"
)

// Maximum numeric mode length and query length for DEC private mode queries (ESC [ ? digits $ p).
const (
	queryModeDigits = 10
	queryMax        = queryModeDigits + 5
)

// queryResponder intercepts terminal queries in PTY output and generates terminal responses.
type queryResponder struct {
	answers [][2][]byte
	pending []byte
}

// newQueryResponder returns a responder configured for the given terminal dimensions, or nil on Windows where ConPTY handles queries.
func newQueryResponder(rows, cols int) *queryResponder {
	if runtime.GOOS == "windows" {
		return nil
	}
	return &queryResponder{answers: [][2][]byte{
		{[]byte("\x1b[5n"), []byte("\x1b[0n")},
		{[]byte("\x1b[18t"), []byte(fmt.Sprintf("\x1b[8;%d;%dt", rows, cols))},
		{[]byte("\x1b[6n"), []byte("\x1b[1;1R")},
	}}
}

// process strips handled queries from data and returns the remaining output along with responses to write back.
func (q *queryResponder) process(data []byte) ([]byte, []byte) {
	if q == nil || len(q.pending) == 0 && bytes.IndexByte(data, 0x1b) < 0 {
		return data, nil
	}
	var output, replies []byte
	for _, b := range data {
		if len(q.pending) == 0 && b != 0x1b {
			output = append(output, b)
			continue
		}
		if b == 0x1b {
			output = append(output, q.pending...)
			q.pending = q.pending[:0]
		}
		q.pending = append(q.pending, b)
		if len(q.pending) == 1 || bytes.Equal(q.pending, []byte("\x1b[")) || q.pending[1] == '[' && !(b >= 0x40 && b <= 0x7e) && len(q.pending) < queryMax {
			continue
		}
		seq, matched := q.pending, false
		for _, answer := range q.answers {
			if bytes.Equal(seq, answer[0]) {
				replies, matched = append(replies, answer[1]...), true
				break
			}
		}
		if !matched {
			var mode []byte
			if len(seq) >= 5 {
				mode = seq[3 : len(seq)-2]
			}
			if bytes.HasPrefix(seq, []byte("\x1b[?")) && bytes.HasSuffix(seq, []byte("$p")) && len(mode) > 0 && len(mode) <= queryModeDigits && digits(mode) {
				replies = append(append(append(replies, "\x1b[?"...), mode...), ";0$y"...)
			} else {
				output = append(output, q.pending...)
			}
		}
		q.pending = q.pending[:0]
	}
	return output, replies
}

// flush returns any incomplete escape sequence buffered at the end of a stream.
func (q *queryResponder) flush() []byte {
	if q == nil {
		return nil
	}
	tail := append([]byte(nil), q.pending...)
	q.pending = q.pending[:0]
	return tail
}

func digits(b []byte) bool {
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
