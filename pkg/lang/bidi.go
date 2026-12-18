package lang

import (
	"errors"
	"sync"

	"golang.org/x/text/unicode/bidi"
)

// Visual returns the left-to-right display order and RTL flags for a line in a right-to-left interface.
// Each entry in order is the source rune index at that screen position, and backward indicates whether that rune needs glyph mirroring.
func Visual(line []rune) (order []int, backward []bool) {
	order, backward = make([]int, len(line)), make([]bool, len(line))
	if len(line) == 0 {
		return order, backward
	}
	var p bidi.Paragraph
	if _, err := p.SetString(string(line), bidi.DefaultDirection(bidi.RightToLeft)); err != nil {
		return reversed(order, backward)
	}
	runs, err := ordered(&p)
	if err != nil || runs.NumRuns() == 0 {
		return reversed(order, backward)
	}
	at := 0
	for i := runs.NumRuns() - 1; i >= 0 && at <= len(line); i-- {
		run := runs.Run(i)
		start, end := run.Pos()
		if start < 0 || end >= len(line) || at+end-start+1 > len(line) {
			return reversed(order, backward)
		}
		if run.Direction() == bidi.RightToLeft {
			for j := end; j >= start; j-- {
				order[at], backward[at], at = j, true, at+1
			}
			continue
		}
		for j := start; j <= end; j++ {
			order[at], at = j, at+1
		}
	}
	if at != len(line) {
		return reversed(order, backward)
	}
	return order, backward
}

// ordered computes bidirectional runs for p, returning an error if ordering panics.
func ordered(p *bidi.Paragraph) (runs bidi.Ordering, err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("bidirectional ordering failed")
		}
	}()
	return p.Order()
}

// reversed fills order with reverse rune indices and marks every position as right-to-left.
func reversed(order []int, backward []bool) ([]int, []bool) {
	for i := range order {
		order[i], backward[i] = len(order)-1-i, true
	}
	return order, backward
}

// mirrored maps directional characters to their right-to-left counterparts, built on first use.
var mirrored = sync.OnceValue(func() map[rune]rune {
	return map[rune]rune{
		'(': ')', ')': '(', '[': ']', ']': '[', '{': '}', '}': '{', '<': '>', '>': '<', '«': '»', '»': '«', '‹': '›', '›': '‹',
		'⟨': '⟩', '⟩': '⟨', '⟦': '⟧', '⟧': '⟦',
		'┌': '┐', '┐': '┌', '└': '┘', '┘': '└', '├': '┤', '┤': '├', '╭': '╮', '╮': '╭', '╰': '╯', '╯': '╰',
		'┏': '┓', '┓': '┏', '┗': '┛', '┛': '┗', '┣': '┫', '┫': '┣', '╔': '╗', '╗': '╔', '╚': '╝', '╝': '╚', '╠': '╣', '╣': '╠',
		'┍': '┑', '┑': '┍', '┕': '┙', '┙': '┕', '┎': '┒', '┒': '┎', '┖': '┚', '┚': '┖', '╒': '╕', '╕': '╒', '╘': '╛', '╛': '╘',
		'╓': '╖', '╖': '╓', '╙': '╜', '╜': '╙', '╞': '╡', '╡': '╞', '╟': '╢', '╢': '╟', '┝': '┥', '┥': '┝', '┠': '┨', '┨': '┠',
		'▶': '◀', '◀': '▶', '▸': '◂', '◂': '▸', '▷': '◁', '◁': '▷', '▹': '◃', '◃': '▹', '►': '◄', '◄': '►', '▻': '◅', '◅': '▻',
		'→': '←', '←': '→', '⇒': '⇐', '⇐': '⇒', '⟶': '⟵', '⟵': '⟶', '↦': '↤', '↤': '↦', '↗': '↖', '↖': '↗', '↘': '↙', '↙': '↘',
		'❯': '❮', '❮': '❯', '❱': '❰', '❰': '❱',
		'▌': '▐', '▐': '▌', '▏': '▕', '▕': '▏', '▖': '▗', '▗': '▖', '▘': '▝', '▝': '▘', '▙': '▟', '▟': '▙', '▛': '▜', '▜': '▛',
		'◖': '◗', '◗': '◖', '⎡': '⎤', '⎤': '⎡', '⎣': '⎦', '⎦': '⎣', '⎢': '⎥', '⎥': '⎢',
	}
})

// Mirror returns the mirrored counterpart of r for directional characters, or r unchanged.
func Mirror(r rune) rune {
	if other, ok := mirrored()[r]; ok {
		return other
	}
	return r
}
