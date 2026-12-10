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

// flanking tracks the layout and scroll state of plugin boxes rendered beside the transcript.
type flanking struct {
	rows         []string
	gutter, band int
	at, origin   [2]int
	scroll       toolsapp.Scroller
	wheel        *wheel.Wheel
	// top and bottom are the window row bounds [top, bottom) for the rendered stack.
	top, bottom int
}

// around returns plugin dock rows above and below the transcript for the focused window.
func (c *chat) around(w int) (top, bottom []string) {
	if c.desk.front != c || c.desk.around.Empty() {
		return nil, nil
	}
	t := c.kit.Env.Theme
	return c.desk.around.Band(toolsapp.DockTop, w, t), c.desk.around.Band(toolsapp.DockBottom, w, t)
}

// cornered overlays corner plugin boxes onto the transcript rows with the current frame inset.
func (c *chat) cornered(body []string, w int) []string {
	if c.desk.front != c || c.desk.around.Empty() {
		return body
	}
	return c.desk.around.Corners(body, w, c.kit.Env.InsetX(), c.kit.Env.Theme)
}

// flank computes and caches beside-transcript plugin layout for the focused window.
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

// besides lays out cached plugin boxes in the right gutter or bottom band alongside the transcript.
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

// aroundRegions lists transcript-adjacent regions that accept pointer input.
var aroundRegions = []string{toolsapp.DockTop, toolsapp.RegionCorners, toolsapp.DockBottom}

// regionAt returns the window coordinates where a transcript-adjacent region begins.
func (c *chat) regionAt(region string) (int, int) {
	switch region {
	case toolsapp.RegionCorners:
		return 0, c.above
	case toolsapp.DockBottom:
		return 0, c.bandAt
	}
	return 0, 0
}

// aroundAt returns the region and local coordinates under (x, y), or "" if outside all regions.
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

// aroundMouse dispatches pointer events to the hovered or dragging transcript-adjacent region.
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

// Origin records the window origin and updates the screen coordinates of beside-transcript plugin boxes.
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
