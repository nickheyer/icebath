package cards

import (
	"image/color"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// ChartSeries is one chart series: its name and its bar color in a theme.
type ChartSeries struct {
	Name  string
	Color func(t theme.Theme) color.Color
}

// ChartSpec describes a chart: events, each in a series, drawn as a timeline of time stretches with one row each, oldest first, and bars
// for each series' count in the stretch. The cursor moves along the stretches, older up and newer down, and the spec's actions run on the
// cursor's stretch.
type ChartSpec struct {
	Title, Glyph, Key string
	// Context is the keymap context for the chart's own actions, and Shared has other active contexts, such as a dialog's rows
	Context string
	Shared  []string
	// Series has the moments' series, in their bars' stacking order
	Series []ChartSeries
	// Moments drawn, read again when the cards' content changed or after a second, the stretches laid out again only when they changed
	Moments func() []render.Moment
	// Intro returns the lines over the legend, such as the chart's subject
	Intro func() []string
	// Detail returns the lines under the chart for the cursor's stretch, such as its events
	Detail func(s render.Stretch) []string
	// Empty returns the card's text while there is nothing to draw
	Empty func() string
	// Actions run on the cursor's stretch, and Free marks the actions that work without a stretch, such as reading again
	Actions map[string]func(c *Chart, s render.Stretch) tea.Cmd
	Free    map[string]bool
	// Primary is the action that a click on the cursor's stretch runs
	Primary string
	// Hints returns the buttons for the cursor's stretch, which is nil without a stretch
	Hints func(c *Chart, s *render.Stretch) []wm.Hint
}

// Chart is a timeline chart card, with its legend over it and the cursor's stretch detail under it.
type Chart struct {
	env  *Env
	spec ChartSpec
	// at is the cursor's stretch by its first moment, kept while the stretches are laid out again. Zero means the newest stretch
	at     time.Time
	cursor int
	// top is the first visible stretch
	top int
	// laid is the last layout: the moments, its room and width, and the stretches and rows it made
	laid struct {
		ok        bool
		moments   []render.Moment
		room, w   int
		look      theme.ID
		stretches []render.Stretch
		grain     render.Grain
		rows      [][]render.ChartRun
	}
	// rowsAt is the first visible stretch's view row, and rowsIn is the visible stretch count, which clicks read
	rowsAt, rowsIn int
	// play is the timeline playing from its first stretch to its last: whether it plays, its frame, and a play count, so a stopped play's
	// frames are dropped
	play struct {
		on         bool
		frame, gen int
	}
	// w is the width at the last paint, and railed reports whether the stretches ran past their rows then, beside a scrollbar. held is one
	// past the thumb row held through a drag, and side has the rows laid beside the scrollbar at the last paint.
	w      int
	railed bool
	held   int
	side   render.Scrolled
	// shot is the last drawn view
	shot chartShot
}

// chartKey has the state a chart's view depends on: the card change count, the size, the theme, the cursor's stretch, the first visible
// stretch, a play's frame and the scrollbar's state.
type chartKey struct {
	news       uint64
	w, h       int
	look       look
	cursor     int
	top        int
	playing    bool
	frame      int
	railed     bool
	held, room int
}

// chartShot is a chart's last drawn view, kept while the key stays the same and for a second at most, because a chart's moments may follow
// the clock.
type chartShot struct {
	ok   bool
	key  chartKey
	at   time.Time
	view string
}

// chartFrames is the frame count of a timeline play, and chartFPS is the frames per second.
const (
	chartFrames = 42
	chartFPS    = 12
)

// chartFrame is a chart play's next frame, for that chart only.
type chartFrame struct {
	chart      *Chart
	gen, frame int
}

func (f chartFrame) Addressee() wm.Card { return f.chart }

// Play plays the timeline from its first stretch to its last in the order it was learned, showing each stretch in turn. Any key stops it at
// its end.
func (c *Chart) Play() tea.Cmd {
	c.play.gen++
	c.play.on, c.play.frame = true, 0
	return c.tick(c.play.gen, 1)
}

// tick returns the play's frame after a pause.
func (c *Chart) tick(gen, frame int) tea.Cmd {
	return tea.Tick(time.Second/chartFPS, func(time.Time) tea.Msg { return chartFrame{chart: c, gen: gen, frame: frame} })
}

// shown returns the stretch count that a play shows at its frame, and all n stretches while nothing plays.
func (c *Chart) shown(n int) int {
	if !c.play.on {
		return n
	}
	return min(n, (c.play.frame*n+chartFrames-2)/(chartFrames-1))
}

func NewChart(env *Env, spec ChartSpec) *Chart {
	return &Chart{env: env, spec: spec}
}

func (c *Chart) Title() string    { return c.spec.Title }
func (c *Chart) Key() string      { return c.spec.Key }
func (c *Chart) Glyph() string    { return c.spec.Glyph }
func (c *Chart) Selectable() bool { return true }
func (c *Chart) Init() tea.Cmd    { return nil }

// Retitle renames the chart, which its hub then uses in its trail.
func (c *Chart) Retitle(title string) { c.spec.Title = title }

func (c *Chart) Contexts() []string {
	var out []string
	if c.spec.Context != "" {
		out = append(out, c.spec.Context)
	}
	return append(append(out, c.spec.Shared...), keys.List)
}

// The stretch under the cursor, false while there is none
func (c *Chart) Stretch() (render.Stretch, bool) {
	if c.cursor < 0 || c.cursor >= len(c.laid.stretches) {
		return render.Stretch{}, false
	}
	return c.laid.stretches[c.cursor], true
}

func (c *Chart) Hints() []wm.Hint {
	if c.spec.Hints == nil {
		return nil
	}
	if s, ok := c.Stretch(); ok {
		return c.spec.Hints(c, &s)
	}
	return c.spec.Hints(c, nil)
}

// Place of the stretch under the cursor among them all
func (c *Chart) Status() string {
	n := len(c.laid.stretches)
	switch {
	case n == 0:
		return ""
	case c.play.on:
		return lang.T("playing, %s of %s", lang.Window().Number(c.shown(n)), lang.Window().Number(n))
	}
	return lang.T("%s of %s", lang.Window().Number(c.cursor+1), lang.Window().Number(n))
}

func (c *Chart) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	switch msg := msg.(type) {
	case chartFrame:
		if msg.gen != c.play.gen || !c.play.on {
			return c, nil
		}
		c.play.frame = msg.frame
		if msg.frame+1 < chartFrames {
			return c, c.tick(msg.gen, msg.frame+1)
		}
		c.play.on = false
		return c, nil
	case tea.KeyPressMsg:
		c.play.on = false
	case wm.ActionMsg:
		c.play.on = false
		if fn, own := c.spec.Actions[msg.ID]; own {
			Stir()
			s, ok := c.Stretch()
			if !ok && !c.spec.Free[msg.ID] {
				return c, nil
			}
			return c, fn(c, s)
		}
		c.move(msg.ID)
	case tea.MouseClickMsg:
		if msg.Button != tea.MouseLeft || msg.Y < c.rowsAt || msg.Y >= c.rowsAt+c.rowsIn {
			return c, nil
		}
		if c.onRail(msg.X) {
			c.railClick(msg.Y - c.rowsAt)
			return c, nil
		}
		picked := c.top + msg.Y - c.rowsAt
		if picked == c.cursor && c.spec.Primary != "" {
			if fn, ok := c.spec.Actions[c.spec.Primary]; ok {
				Stir()
				s, _ := c.Stretch()
				return c, fn(c, s)
			}
		}
		c.pick(picked)
	case tea.MouseMotionMsg:
		if c.held > 0 {
			c.scrollTo(c.rail().DragTo(msg.Y-c.rowsAt, c.held-1))
		}
	case tea.MouseReleaseMsg:
		c.held = 0
	case tea.MouseWheelMsg:
		if msg.Button == tea.MouseWheelUp {
			c.move("list.up")
		} else {
			c.move("list.down")
		}
	}
	return c, nil
}

// rail returns the scrollbar beside the visible stretches, capped with their paging keys.
func (c *Chart) rail() Scrollbar {
	return Scrollbar{Height: c.rowsIn, Total: len(c.laid.stretches), Offset: c.top, Visible: c.rowsIn, Up: c.env.Keys.First("list.page.up"),
		Down: c.env.Keys.First("list.page.down")}
}

// onRail reports whether column x lies on the scrollbar's rail beside the stretches at the last paint.
func (c *Chart) onRail(x int) bool { return c.railed && x >= c.w-space.Rail }

// Grabs reports whether a press at the cell grabs the thumb on the scrollbar beside the stretches.
func (c *Chart) Grabs(x, y int) bool {
	return y >= c.rowsAt && y < c.rowsAt+c.rowsIn && c.onRail(x) && c.rail().OnTrack(y-c.rowsAt)
}

// railClick pages the stretches for a click on a scrollbar cap at row, and grabs the thumb for a click on its track.
func (c *Chart) railClick(row int) {
	g := c.rail()
	switch hit, _ := g.Hit(row); hit {
	case ScrollPageUp:
		c.move("list.page.up")
	case ScrollPageDown:
		c.move("list.page.down")
	case ScrollJump:
		c.held = g.Grab(row) + 1
		c.scrollTo(g.DragTo(row, c.held-1))
	}
}

// scrollTo shows the stretches from top on, and it moves the cursor onto the nearest shown stretch when the cursor was out of sight.
func (c *Chart) scrollTo(top int) {
	c.top = min(max(top, 0), max(len(c.laid.stretches)-c.rowsIn, 0))
	switch {
	case c.cursor < c.top:
		c.pick(c.top)
	case c.cursor >= c.top+c.rowsIn:
		c.pick(c.top + c.rowsIn - 1)
	}
}

// Moves the cursor for a list movement action: up to an older stretch, down to a newer one
func (c *Chart) move(id string) {
	page := max(c.rowsIn-1, 1)
	switch id {
	case "list.up":
		c.pick(c.cursor - 1)
	case "list.down":
		c.pick(c.cursor + 1)
	case "list.page.up":
		c.pick(c.cursor - page)
	case "list.page.down":
		c.pick(c.cursor + page)
	case "list.top":
		c.pick(0)
	case "list.bottom":
		c.pick(len(c.laid.stretches) - 1)
	}
}

// Puts the cursor on the stretch, held among them
func (c *Chart) pick(i int) {
	if len(c.laid.stretches) == 0 {
		return
	}
	c.cursor = min(max(i, 0), len(c.laid.stretches)-1)
	c.at = c.laid.stretches[c.cursor].Start
}

// colors returns the series colors in the theme.
func (c *Chart) colors(t theme.Theme) []color.Color {
	out := make([]color.Color, len(c.spec.Series))
	for i, series := range c.spec.Series {
		if series.Color != nil {
			out[i] = series.Color(t)
		}
	}
	return out
}

// lay lays the moments out in stretches that fit the room and in rows that fit the width, again only when either or the moments changed.
// The cursor stays on its stretch, otherwise it goes to the newest stretch.
func (c *Chart) lay(moments []render.Moment, room, w int, t theme.Theme) {
	l := &c.laid
	if l.ok && l.room == room && l.w == w && l.look == t.ID() && slices.Equal(l.moments, moments) {
		return
	}
	l.ok, l.room, l.w, l.look, l.moments = true, room, w, t.ID(), slices.Clone(moments)
	l.stretches, l.grain = render.Stretches(moments, len(c.spec.Series), room, time.Local)
	l.rows = render.Timeline(l.stretches, w, render.ChartGlyphsOf(t))
	c.cursor = len(l.stretches) - 1
	if !c.at.IsZero() {
		for i, s := range l.stretches {
			if !s.Start.After(c.at) {
				c.cursor = i
			}
		}
	}
	c.pick(c.cursor)
}

// legend returns the series legend in rows at most tw columns wide, set at the text column: each series' mark in its color, its name and
// its moment count. A series never breaks over two rows.
func (c *Chart) legend(moments []render.Moment, colors []color.Color, tw int, t theme.Theme) []string {
	counts := make([]int, len(c.spec.Series))
	for _, m := range moments {
		if m.Series >= 0 && m.Series < len(counts) {
			counts[m.Series]++
		}
	}
	mark := strings.Repeat(render.ChartGlyphsOf(t).Fill, 2)
	sep := strings.Repeat(" ", render.ColumnGap)
	var rows []string
	row := ""
	for i, series := range c.spec.Series {
		swatch := mark
		if colors[i] != nil {
			swatch = render.Paint(lipgloss.NewStyle().Foreground(colors[i]), mark)
		}
		part := swatch + " " + series.Name + render.Dim(" "+lang.Window().Number(counts[i]), t)
		switch {
		case row == "":
			row = part
		case ansi.StringWidth(row+sep+part) <= tw:
			row += sep + part
		default:
			rows = append(rows, leadPad+row)
			row = part
		}
	}
	if row != "" {
		rows = append(rows, leadPad+row)
	}
	return rows
}

// View returns the chart, drawn again only when the cards' content, the size, the theme, the cursor, the visible stretches or a play's frame
// changed, or after a second.
func (c *Chart) View(w, h int) string {
	t := c.env.Theme
	if s := &c.shot; s.ok && s.key == c.key(w, h, t) && time.Since(s.at) < time.Second {
		return s.view
	}
	view := c.draw(w, h, t)
	c.shot = chartShot{ok: true, key: c.key(w, h, t), at: time.Now(), view: view}
	return view
}

// key returns the state the chart's view depends on now.
func (c *Chart) key(w, h int, t theme.Theme) chartKey {
	return chartKey{news: news.Load(), w: w, h: h, look: lookOf(t), cursor: c.cursor, top: c.top, playing: c.play.on, frame: c.play.frame,
		railed: c.railed, held: c.held, room: c.rowsIn}
}

// draw returns the chart in a pane w columns wide: the intro, the legend and the scale over the chart, a gap apart, then the visible
// stretches with the cursor's mark beside its stretch and a scrollbar while they run past their rows, then the running total's trail, and
// under a rule the detail for the cursor's stretch. Every block starts at the text column.
func (c *Chart) draw(w, h int, t theme.Theme) string {
	c.w = w
	tw, lw := textWidth(w), lineWidth(w)
	var moments []render.Moment
	if c.spec.Moments != nil {
		moments = c.spec.Moments()
	}
	var head []string
	if c.spec.Intro != nil {
		for _, line := range c.spec.Intro() {
			for _, part := range wrapWords(line, tw) {
				head = append(head, leadPad+part)
			}
		}
	}
	if len(head) > 0 {
		head = append(head, gaps()...)
	}
	if len(moments) == 0 {
		c.laid.ok, c.laid.stretches, c.rowsIn, c.railed, c.held = false, nil, 0, false, 0
		empty := lang.T("Nothing happened yet.")
		if c.spec.Empty != nil {
			empty = c.spec.Empty()
		}
		return footed(append(head, strings.Split(emptyView(w, max(h-len(head), 1), empty, t), "\n")...), nil, h)
	}
	colors := c.colors(t)
	head = append(head, c.legend(moments, colors, tw, t)...)
	// The chart takes the rows that the head leaves, less a third of the height for the detail under its rule, and less the trail's row.
	// The scale over the chart is known only after the stretches are laid out, so they are laid out again with fewer rows when the scale
	// wraps to more than one row
	keep := 0
	if c.spec.Detail != nil {
		keep = max(h/3, 3) + ruled
	}
	room := func(scale int) int { return max(h-len(head)-scale-space.Gap-1-keep, 3) }
	c.lay(moments, room(1), tw, t)
	scale := c.scale(tw, t)
	if len(scale) > 1 {
		c.lay(moments, room(len(scale)), tw, t)
		scale = c.scale(tw, t)
	}
	head = append(append(head, scale...), gaps()...)
	l := &c.laid
	shown := min(l.room, len(l.stretches))
	if c.cursor < c.top {
		c.top = c.cursor
	}
	if c.cursor >= c.top+shown {
		c.top = c.cursor - shown + 1
	}
	c.top = min(max(c.top, 0), max(len(l.stretches)-shown, 0))
	painted := render.PaintTimeline(l.rows, colors, t, c.cursor)
	out := head
	c.rowsAt, c.rowsIn = len(out), shown
	// A play shows the stretches up to its frame and leaves the later rows blank
	visible := c.shown(len(l.stretches))
	rows := make([]string, 0, shown)
	for i := c.top; i < c.top+shown; i++ {
		if i >= visible {
			rows = append(rows, "")
			continue
		}
		margin := leadPad
		if i == c.cursor && !c.play.on {
			margin = render.Warm(t.Glyphs.Cursor, t) + strings.Repeat(" ", space.Lead-space.Mark)
		}
		rows = append(rows, render.Fit(margin+painted[i], lw, t))
	}
	c.railed = len(l.stretches) > shown
	if !c.railed {
		c.held = 0
	} else {
		rows = c.side.Lay(c.rail(), rows, w, t)
	}
	out = append(out, rows...)
	// The trail's row stays blank until a play shows every stretch, so nothing under it moves
	if len(painted) > len(l.stretches) {
		trail := ""
		if visible == len(l.stretches) {
			trail = render.Fit(leadPad+painted[len(painted)-1], lw, t)
		}
		out = append(out, trail)
	}
	if s, ok := c.Stretch(); ok && c.spec.Detail != nil {
		out = append(append(append(out, gaps()...), render.Divider(w, t)), gaps()...)
		for _, line := range c.spec.Detail(s) {
			for _, part := range wrapWords(line, tw) {
				out = append(out, leadPad+part)
			}
		}
	}
	return footed(out, nil, h)
}

// scale returns the chart's grain and the days it spans, wrapped to at most tw columns and set at the text column.
func (c *Chart) scale(tw int, t theme.Theme) []string {
	l := &c.laid
	if len(l.stretches) == 0 {
		return nil
	}
	first, last := l.stretches[0].Start, l.stretches[len(l.stretches)-1].End.Add(-time.Second)
	var lines []string
	for _, part := range wrapWords(scaleOf(l.grain, first, last), tw) {
		lines = append(lines, leadPad+render.Dim(part, t))
	}
	return lines
}

// scaleOf returns the chart's grain and the days it spans, in the window's language.
func scaleOf(grain render.Grain, first, last time.Time) string {
	said := lang.Window()
	from, to := said.Date(first), said.Date(last)
	switch grain {
	case render.Weekly:
		return lang.T("One row a week, from %s to %s.", from, to)
	case render.Monthly:
		return lang.T("One row a month, from %s to %s.", from, to)
	case render.Yearly:
		return lang.T("One row a year, from %s to %s.", from, to)
	}
	return lang.T("One row a day, from %s to %s.", from, to)
}
