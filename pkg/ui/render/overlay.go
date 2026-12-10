package render

import (
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// Corner specifies which corner of the base rows receives an overlay stack.
type Corner int

const (
	TopLeft Corner = iota
	TopRight
	BottomLeft
	BottomRight
)

// Lay composites stack onto the given corner of rows at width without mutating rows,
// truncating or padding each covered base line around the overlay row.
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

// Beside arranges boxes side by side, right-aligned within width with gap spaces between boxes,
// padding shorter boxes and narrower rows so columns align.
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
