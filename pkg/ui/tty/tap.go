package tty

import (
	"bytes"

	tea "charm.land/bubbletea/v2"
)

// ColorAnswerMsg carries the full terminal reply to a background color query, OSC 11, or a foreground color query, OSC 10, verbatim. The
// model reads it instead of the Bubble Tea color messages, which scale one digit and three digit hex parts wrongly and read a part that
// is not a number as nothing. The program drops those Bubble Tea messages wherever it reads the answers itself
type ColorAnswerMsg struct {
	Reply      string
	Foreground bool
}

// maxAnswer is the maximum length, in bytes, that the scan keeps for an unfinished color answer. A longer unfinished sequence is not a
// color answer
const maxAnswer = 256

// colorScan watches the terminal input for color answers and sends each full answer to the program while the bytes pass. An answer split
// between two reads waits until its end arrives, and the scan stops waiting on an answer with no end within maxAnswer bytes
type colorScan struct {
	send func(tea.Msg)
	held []byte
}

// scan looks through chunk, after any bytes kept from the last read, for color answers. It keeps the start of an answer that has no end
// in the data so far
func (s *colorScan) scan(chunk []byte) {
	data := append(s.held, chunk...)
	s.held = nil
	for len(data) > 0 {
		start := bytes.Index(data, []byte("\x1b]1"))
		if start < 0 {
			// The start of an answer cut off by the end of the read waits for the rest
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
