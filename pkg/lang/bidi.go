package lang

import (
	"errors"

	"golang.org/x/text/unicode/bidi"
)

// Order a line of a right to left interface is shown in on a terminal that reorders nothing: for each place on the screen from the left,
// the index of the character of the line that goes there. The line is read as a paragraph of a right to left language by the Unicode
// bidirectional algorithm, so runs of right to left letters read from the right, words and numbers of left to right scripts keep their
// order, and what stood first stands rightmost. Each character is one rune standing for one cell, wide or not. Beside the order, whether
// the character at each place is read right to left, which takes the mirrored form of a character that points a way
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

// Runs of the paragraph, an error for a text the algorithm can't order
func ordered(p *bidi.Paragraph) (runs bidi.Ordering, err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("bidirectional ordering failed")
		}
	}()
	return p.Order()
}

// Indexes of a line from its end to its start, each read right to left
func reversed(order []int, backward []bool) ([]int, []bool) {
	for i := range order {
		order[i], backward[i] = len(order)-1-i, true
	}
	return order, backward
}

// Characters that point a way or open a side, each with its counterpart, which a line shown right to left takes in its place
var mirrored = map[rune]rune{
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

// The character a line shown right to left takes in place of the one given: its counterpart for one that points a way or opens a side,
// the same character for any other
func Mirror(r rune) rune {
	if other, ok := mirrored[r]; ok {
		return other
	}
	return r
}
