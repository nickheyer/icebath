package tty

import (
	"bytes"

	tea "charm.land/bubbletea/v2"
)

// ColorAnswerMsg wraps a verbatim OSC 10 or OSC 11 color reply from the terminal.
// The model uses this instead of Bubble Tea's parsed color messages, which mis-scale 1- and 3-digit hex parts.
type ColorAnswerMsg struct {
	Reply      string
	Foreground bool
}

// maxAnswer caps the buffered byte length of an incomplete OSC 10/11 reply.
const maxAnswer = 256

// colorScan scans terminal input for complete OSC 10/11 replies, buffering partial replies across reads.
type colorScan struct {
	send func(tea.Msg)
	held []byte
}

// scan inspects chunk after any buffered bytes and dispatches complete color replies.
func (s *colorScan) scan(chunk []byte) {
	data := append(s.held, chunk...)
	s.held = nil
	for len(data) > 0 {
		start, introLen := osc1Start(data)
		if start < 0 {
			// Buffer a trailing partial introducer sequence until the next read.
			if tail := partialOSC1Tail(data); tail >= 0 {
				s.held = append([]byte(nil), data[tail:]...)
			}
			return
		}
		rest := data[start:]
		if len(rest) < introLen+3 {
			s.held = append([]byte(nil), rest...)
			return
		}
		if code := rest[introLen+1]; code != '0' && code != '1' || rest[introLen+2] != ';' {
			data = rest[introLen:]
			continue
		}
		end, size := bytes.IndexByte(rest, '\a'), 1
		if utf8ST := bytes.Index(rest, []byte("\xc2\x9c")); utf8ST >= 0 && (end < 0 || utf8ST < end) {
			end, size = utf8ST, 2
		}
		if c1 := bytes.IndexByte(rest, 0x9c); c1 >= 0 && (end < 0 || c1 < end) {
			end, size = c1, 1
		}
		if st := bytes.Index(rest, []byte("\x1b\\")); st >= 0 && (end < 0 || st < end) {
			end, size = st, 2
		}
		if end < 0 {
			if len(rest) <= maxAnswer {
				s.held = append([]byte(nil), rest...)
				return
			}
			data = rest[introLen:]
			continue
		}
		s.send(ColorAnswerMsg{Reply: string(rest[:end+size]), Foreground: rest[introLen+1] == '0'})
		data = rest[end+size:]
	}
}

// osc1Start finds the earliest OSC 1x prefix ("\x1b]1", "\xc2\x9d1", or "\x9d1") and returns its index and introducer byte length before '1'.
func osc1Start(data []byte) (start, introLen int) {
	start = -1
	for _, p := range []struct {
		seq []byte
		len int
	}{
		{[]byte("\x1b]1"), 2},
		{[]byte("\xc2\x9d1"), 2},
		{[]byte("\x9d1"), 1},
	} {
		if i := bytes.Index(data, p.seq); i >= 0 && (start < 0 || i < start) {
			start, introLen = i, p.len
		}
	}
	return start, introLen
}

// partialOSC1Tail returns the start offset of a trailing partial OSC 1x prefix at the end of data, or -1 if none.
func partialOSC1Tail(data []byte) int {
	n := len(data)
	switch {
	case n >= 2 && data[n-2] == 0x1b && data[n-1] == ']':
		return n - 2
	case n >= 2 && data[n-2] == 0xc2 && data[n-1] == 0x9d:
		return n - 2
	case n >= 1 && (data[n-1] == 0x1b || data[n-1] == 0xc2 || data[n-1] == 0x9d):
		return n - 1
	default:
		return -1
	}
}
