package render

import (
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// Corner is the corner of the rows that Lay puts a stack of rows over.
type Corner int

const (
	TopLeft Corner = iota
	TopRight
	BottomLeft
	BottomRight
)

// Lay returns the rows at the width with the stack over the corner. Each covered row splits at the stack's edge: the stack's row takes the
// columns it covers, and the row keeps the rest. This composes the two without cutting any text out of the stack. The caller sizes the stack to fit
// the rows, and stack rows past the last row only guard against a taller stack. It leaves the given rows unchanged.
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

// Beside returns boxes side by side at the right of rows at the width, with gap blank columns between each two boxes, the inset that
// windows keep between each other. A box shorter than the tallest box is padded with blank rows, and a row narrower than its box's widest
// row is padded with blanks, so the next box lines up.
func Beside(boxes [][]string, width, gap int) []string {
	tall := 0
	for _, box := range boxes {
		tall = max(tall, len(box))
	}
	out := make([]string, tall)
	placed := false
	for _, box := range boxes {
		cols := 0
		for _, row := range box {
			cols = max(cols, ansi.StringWidth(row))
		}
		if cols == 0 {
			continue
		}
		between := ""
		if placed {
			between = strings.Repeat(" ", max(gap, 0))
		}
		placed = true
		for i := range out {
			cell := ""
			if i < len(box) {
				cell = box[i]
			}
			out[i] += between + cell + strings.Repeat(" ", cols-ansi.StringWidth(cell))
		}
	}
	for i := range out {
		out[i] = strings.Repeat(" ", max(width-ansi.StringWidth(out[i]), 0)) + out[i]
	}
	return out
}
