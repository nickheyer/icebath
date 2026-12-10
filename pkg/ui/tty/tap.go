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
		start := bytes.Index(data, []byte("\x1b]1"))
		if start < 0 {
			// Buffer a trailing partial ESC sequence until the next read.
			if at := bytes.LastIndexByte(data, 0x1b); at >= 0 && len(data)-at < 3 {
				s.held = append([]byte(nil), data[at:]...)
			}
			return
		}
		rest := data[start:]
		if len(rest) < 5 {
			s.held = append([]byte(nil), rest...)
			return
		}
		if code := rest[3]; code != '0' && code != '1' || rest[4] != ';' {
			data = rest[2:]
			continue
		}
		end, size := bytes.IndexByte(rest, '\a'), 1
		if st := bytes.Index(rest, []byte("\x1b\\")); st >= 0 && (end < 0 || st < end) {
			end, size = st, 2
		}
		if end < 0 {
			if len(rest) <= maxAnswer {
				s.held = append([]byte(nil), rest...)
				return
			}
			data = rest[2:]
			continue
		}
		s.send(ColorAnswerMsg{Reply: string(rest[:end+size]), Foreground: rest[3] == '0'})
		data = rest[end+size:]
	}
}
