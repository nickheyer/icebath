package term

import (
	"bytes"
	"sort"
	"strings"
	"unicode"
)

// maxMatches caps the number of search matches returned.
const maxMatches = 10000

// Match identifies a highlighted column range on an absolute row.
type Match struct {
	Row      uint64
	From, To int
}

// Find returns all matches for query across scrollback and screen (case-insensitive when query is all lowercase).
func (e *Emulator) Find(query string) []Match {
	e.mu.Lock()
	defer e.mu.Unlock()
	if query == "" {
		return nil
	}
	return e.find(query, e.first, maxMatches)
}

// Refind incrementally updates matches since row since, retaining cached matches above since's logical row and re-searching from there.
// It returns the updated matches (capped at maxMatches), the count of evicted leading matches, and the current screen base row.
func (e *Emulator) Refind(query string, old []Match, since uint64) ([]Match, int, uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	base := e.base()
	if query == "" {
		return nil, len(old), base
	}
	from := e.logicalStart(max(since, e.first))
	lo := sort.Search(len(old), func(i int) bool { return old[i].Row >= e.first })
	hi := max(sort.Search(len(old), func(i int) bool { return old[i].Row >= from }), lo)
	out := append(old[:copy(old, old[lo:hi])], e.find(query, from, maxMatches)...)
	gone := lo
	if over := len(out) - maxMatches; over > 0 {
		out = out[:copy(out, out[over:])]
		gone += over
	}
	return out, gone, base
}

// logicalStart returns the first row of the logical line containing row, following soft wraps back to e.first.
func (e *Emulator) logicalStart(row uint64) uint64 {
	for row > e.first {
		prev, ok := e.row(row - 1)
		if !ok || !prev.Wrapped {
			break
		}
		row--
	}
	return row
}

// find searches logical lines starting at from, returning at most limit matches.
func (e *Emulator) find(query string, from uint64, limit int) []Match {
	fold := strings.IndexFunc(query, unicode.IsUpper) < 0
	if fold {
		query = strings.ToLower(query)
	}
	q := []byte(query)
	var out []Match
	var text []byte
	var cols []Pos
	last := e.base() + uint64(len(e.scr.lines))
	for row := from; row < last && len(out) < limit; {
		var next uint64
		text, cols, next = e.logical(row, fold, text[:0], cols[:0])
		for at := 0; at < len(text); {
			i := bytes.Index(text[at:], q)
			if i < 0 {
				break
			}
			start, end := at+i, at+i+len(query)-1
			out = append(out, segments(cols[start:end+1])...)
			at = start + 1
			if len(out) >= limit {
				break
			}
		}
		row = next
	}
	return out
}

// logical extracts the text and column positions for the logical line starting at row, reusing the provided buffers.
func (e *Emulator) logical(row uint64, fold bool, text []byte, cols []Pos) ([]byte, []Pos, uint64) {
	for {
		l, ok := e.row(row)
		if !ok {
			return text, cols, row + 1
		}
		for x, c := range l.Cells {
			if c.Width == 0 {
				continue
			}
			content := c.Content
			if fold {
				content = strings.ToLower(content)
			}
			for range len(content) {
				cols = append(cols, Pos{row, x})
			}
			text = append(text, content...)
		}
		row++
		if !l.Wrapped {
			return text, cols, row
		}
	}
}

// segments splits a match's cell positions into one Match per covered row.
func segments(cols []Pos) []Match {
	var out []Match
	for _, p := range cols {
		if n := len(out); n > 0 && out[n-1].Row == p.Row {
			out[n-1].To = p.Col
			continue
		}
		out = append(out, Match{Row: p.Row, From: p.Col, To: p.Col})
	}
	return out
}
