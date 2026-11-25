package render

import (
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// Corner of rows a stack of rows is laid over
type Corner int

const (
	TopLeft Corner = iota
	TopRight
	BottomLeft
	BottomRight
)

// Rows of the width with the stack laid over the corner, the stack cut to the rows there are; the rows given are left as they are
func Lay(rows, stack []string, corner Corner, width int) []string {
	out := slices.Clone(rows)
	stack = stack[:min(len(stack), len(out))]
	first := 0
	if corner == BottomLeft || corner == BottomRight {
		first = len(out) - len(stack)
	}
	for i, row := range stack {
		cols := ansi.StringWidth(row)
		line := out[first+i]
		if corner == TopLeft || corner == BottomLeft {
			rest := ""
			if ansi.StringWidth(line) > cols {
				rest = ansi.TruncateLeft(line, cols, "")
			}
			out[first+i] = row + rest
			continue
		}
		keep := max(width-cols, 0)
		left := ansi.Truncate(line, keep, "")
		out[first+i] = left + strings.Repeat(" ", max(keep-ansi.StringWidth(left), 0)) + row
	}
	return out
}

// Boxes side by side at the right of rows of the width, one blank column after each, a box shorter than the tallest padded with blank rows
// and a row narrower than the widest of its box padded with blanks, so the box after it stands straight
func Beside(boxes [][]string, width int) []string {
	tall := 0
	for _, box := range boxes {
		tall = max(tall, len(box))
	}
	out := make([]string, tall)
	for _, box := range boxes {
		cols := 0
		for _, row := range box {
			cols = max(cols, ansi.StringWidth(row))
		}
		if cols == 0 {
			continue
		}
		for i := range out {
			cell := ""
			if i < len(box) {
				cell = box[i]
			}
			out[i] += cell + strings.Repeat(" ", cols-ansi.StringWidth(cell)+1)
		}
	}
	for i := range out {
		out[i] = strings.Repeat(" ", max(width-ansi.StringWidth(out[i]), 0)) + out[i]
	}
	return out
}
