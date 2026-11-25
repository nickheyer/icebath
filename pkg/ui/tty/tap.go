package tty

import (
	"bytes"

	tea "charm.land/bubbletea/v2"
)

// What the terminal answered of the color of its background, OSC 11, or of its foreground, OSC 10, whole as it sent it: the model takes it
// in place of Bubble Tea's own reading of it, which scales parts of one or three hex digits wrongly and reads a part that is no number as
// nothing, and which the program holds back where it reads the answers itself
type ColorAnswerMsg struct {
	Reply      string
	Foreground bool
}

// Longest an answer of a color is, past which what started like one is no answer
const maxAnswer = 256

// Watches what the terminal sends for the answers of a color, handing each to the program whole as it passes: an answer split between two
// reads is held until its end comes, and one that never ends within its length is let go of
type colorScan struct {
	send func(tea.Msg)
	held []byte
}

// Looks through what was read for answers of a color, holding the start of one whose end has not come yet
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
