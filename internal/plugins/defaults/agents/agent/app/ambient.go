package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
)

// flanking is the last drawing of the boxes that plugins show beside the transcript. It has their rows, the gutter's columns or the band's
// rows, the content cell where the first row starts, and the screen cell where the content starts. The first row is above the window's
// first row while the gutter is scrolled down. A stack taller than the transcript scrolls beside the gutter's own scrollbar, and the scroll
// position stays across drawings.
type flanking struct {
	rows         []string
	gutter, band int
	at, origin   [2]int
	scroll       toolsapp.Scroller
	wheel        *wheel.Wheel
	// top and bottom are the window rows that show the stack, from the first up to one past the last
	top, bottom int
}

// around returns the rows that plugin boxes take above and under the transcript. Only the visible window shows them.
func (c *chat) around(w int) (top, bottom []string) {
	if c.desk.front != c || c.desk.around.Empty() {
		return nil, nil
	}
	t := c.kit.Env.Theme
	return c.desk.around.Band(toolsapp.DockTop, w, t), c.desk.around.Band(toolsapp.DockBottom, w, t)
}

// cornered returns the transcript's rows with the boxes that plugins show in its corners laid over them, each set off from the transcript
// by a margin as wide as the current frame inset. Only the visible window shows them.
func (c *chat) cornered(body []string, w int) []string {
	if c.desk.front != c || c.desk.around.Empty() {
		return body
	}
	return c.desk.around.Corners(body, w, c.kit.Env.InsetX(), c.kit.Env.Theme)
}

// flank reads the boxes that plugins show beside a transcript w columns wide and rows tall, for the focused window only, and keeps their
// rows and the room they take. A band under the transcript takes space.Gap more rows above its boxes, to part it from the transcript.
func (c *chat) flank(w, rows int) {
	c.flanked = flanking{origin: c.flanked.origin, scroll: c.flanked.scroll, wheel: c.flanked.wheel}
	if c.desk.front != c || c.desk.around.Empty() {
		return
	}
	c.flanked.rows, c.flanked.gutter, c.flanked.band = c.desk.around.Beside(w, rows, c.kit.Env.Theme)
	if c.flanked.band > 0 {
		c.flanked.band += space.Gap
	}
}

// besides returns the transcript region's rows, the transcript wide columns across, with the plugins' boxes laid in the room they took: in
// the gutter at the transcript's right, toolsapp.FlankPad blank columns at their left and the gutter's scrollbar rail at their right, or in
// the band under the transcript, ending at the transcript's last text column, short of the scrollbar's rail. The boxes sit at the gutter's
// foot while they fit, and scroll beside the gutter's scrollbar while they are taller than the transcript.
func (c *chat) besides(body []string, wide, tall int) []string {
	f := &c.flanked
	if f.gutter == 0 {
		f.scroll.Hide()
	}
	if len(f.rows) == 0 {
		return body
	}
	cols := ansi.StringWidth(f.rows[0])
	side := strings.Repeat(" ", toolsapp.FlankPad)
	if f.gutter > 0 {
		first := max(len(body)-len(f.rows), 0)
		stack := make([]string, first, first+len(f.rows))
		for _, row := range f.rows {
			stack = append(stack, side+row)
		}
		gutter := f.scroll.Lay(stack, wide, c.above, f.gutter, len(body), "", "", nil, c.kit.Env.Theme)
		for i := range body {
			body[i] = render.Fit(body[i], wide) + gutter[i]
		}
		f.at = [2]int{wide + toolsapp.FlankPad, c.above + first - f.scroll.Top()}
		f.top, f.bottom = c.above, c.above+len(body)
		return body
	}
	left, first := max(lineWidth(wide)-cols, 0), tall+space.Gap
	pad := strings.Repeat(" ", left)
	for i, row := range f.rows {
		if first+i < len(body) {
			body[first+i] = pad + row
		}
	}
	f.at = [2]int{left, c.above + first}
	f.top, f.bottom = f.at[1], f.at[1]+len(f.rows)
	return body
}

// aroundRegions lists the regions around the transcript with ambients that take the pointer.
var aroundRegions = []string{toolsapp.DockTop, toolsapp.RegionCorners, toolsapp.DockBottom}

// regionAt returns the window cell where a region around the transcript starts in the last drawing: the band above the transcript at the
// window's top, the corners over the transcript's rows, and the band under the transcript where the docks start.
func (c *chat) regionAt(region string) (int, int) {
	switch region {
	case toolsapp.RegionCorners:
		return 0, c.above
	case toolsapp.DockBottom:
		return 0, c.bandAt
	}
	return 0, 0
}

// aroundAt returns the region around the transcript with ambient rows that take the pointer on the window cell x, y, and the cell counted
// in the region. It returns "" when no such rows are there, and always for a window that does not show the plugins' boxes.
func (c *chat) aroundAt(x, y int) (string, int, int) {
	if c.desk.front != c || c.desk.around.Empty() {
		return "", 0, 0
	}
	for _, region := range aroundRegions {
		rx, ry := c.regionAt(region)
		if c.desk.around.On(region, x-rx, y-ry) {
			return region, x - rx, y - ry
		}
	}
	return "", 0, 0
}

// aroundMouse delivers a mouse message to the ambient with rows under the pointer. A move or a release goes to the ambient that has a drag.
// It reports whether an ambient took the message. A press that an ambient grabs keeps the drag with that ambient until the button comes up.
func (c *chat) aroundMouse(msg tea.MouseMsg) bool {
	mo := msg.Mouse()
	switch msg.(type) {
	case tea.MouseMotionMsg, tea.MouseReleaseMsg:
		region := c.aroundHeld
		if region == "" {
			return false
		}
		if _, up := msg.(tea.MouseReleaseMsg); up {
			c.aroundHeld = ""
		}
		rx, ry := c.regionAt(region)
		c.desk.around.Pointer(region, mo.X-rx, mo.Y-ry, msg)
		return true
	}
	region, x, y := c.aroundAt(mo.X, mo.Y)
	if region == "" {
		return false
	}
	if click, ok := msg.(tea.MouseClickMsg); ok && click.Button == tea.MouseLeft && c.desk.around.Grabs(region, x, y) {
		c.aroundHeld = region
	}
	c.desk.around.Pointer(region, x, y, msg)
	return true
}

// Origin records the screen cell where the window content starts, before the window is drawn, and gives the plugin boxes beside the
// transcript their screen position.
func (c *chat) Origin(x, y int) {
	c.flanked.origin = [2]int{x, y}
	if c.desk.front != c || c.desk.around.Empty() {
		return
	}
	f := c.flanked
	if len(f.rows) == 0 {
		c.desk.around.Seat(0, 0, 0, 0)
		return
	}
	c.desk.around.Seat(x+f.at[0], y+f.at[1], y+f.top, y+f.bottom)
}
