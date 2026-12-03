package app

import (
	"strings"

	"github.com/charmbracelet/x/ansi"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// What plugins show beside the transcript as last drawn: its rows, the columns of the gutter or the rows of the band it takes, the cell
// of the content its first row starts at, and the cell of the screen the content starts at
type flanking struct {
	rows         []string
	gutter, band int
	at, origin   [2]int
}

// Rows that what plugins show take above the transcript and under it, for the window in view alone
func (c *chat) around(w int) (top, bottom []string) {
	if c.desk.front != c || c.desk.around.Empty() {
		return nil, nil
	}
	t := c.kit.Env.Theme
	return c.desk.around.Band(toolsapp.DockTop, w, t), c.desk.around.Band(toolsapp.DockBottom, w, t)
}

// Rows of the transcript with what plugins show in its corners laid over them, for the window in view alone
func (c *chat) cornered(body []string, w int) []string {
	if c.desk.front != c || c.desk.around.Empty() {
		return body
	}
	return c.desk.around.Corners(body, w, c.kit.Env.Theme)
}

// Takes what plugins show beside a transcript of the width and rows, for the window in view alone, keeping its rows and the room they take
func (c *chat) flank(w, rows int) {
	c.flanked = flanking{origin: c.flanked.origin}
	if c.desk.front != c || c.desk.around.Empty() {
		return
	}
	c.flanked.rows, c.flanked.gutter, c.flanked.band = c.desk.around.Beside(w, rows, c.kit.Env.Theme)
}

// Rows of the window's transcript region, the transcript wide columns across, with what plugins show beside it laid in the room it took: at
// the foot of the gutter at its right, or in the band under it, one blank column at each side of it
func (c *chat) besides(body []string, wide, tall int) []string {
	f := &c.flanked
	if len(f.rows) == 0 {
		return body
	}
	t := c.kit.Env.Theme
	cols := ansi.StringWidth(f.rows[0])
	if f.gutter > 0 {
		first := len(body) - len(f.rows)
		blank := strings.Repeat(" ", f.gutter)
		for i := range body {
			cell := blank
			if i >= first {
				cell = " " + f.rows[i-first] + strings.Repeat(" ", max(f.gutter-cols-1, 0))
			}
			body[i] = render.Fit(body[i], wide, t) + cell
		}
		f.at = [2]int{wide + 1, c.above + first}
		return body
	}
	pad := strings.Repeat(" ", max(wide-cols-1, 0))
	for i, row := range f.rows {
		if tall+i < len(body) {
			body[tall+i] = pad + row + " "
		}
	}
	f.at = [2]int{max(wide-cols-1, 0), c.above + tall}
	return body
}

// Cell of the screen the window's content starts at, told before it is drawn, so what plugins show beside the transcript learns where it
// stands
func (c *chat) Origin(x, y int) {
	c.flanked.origin = [2]int{x, y}
	if c.desk.front != c || c.desk.around.Empty() {
		return
	}
	f := c.flanked
	c.desk.around.Seat(x+f.at[0], y+f.at[1], len(f.rows) > 0)
}
