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
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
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
	// Intro returns the lines over the legend, such as the chart's subject. The lines must not change while the chart is open, because
	// everything in the chart sits under them: the chart keeps the row count that they first took at a width, cutting longer lines and
	// padding shorter ones
	Intro func() []string
	// Detail returns the lines under the chart for the cursor's stretch, such as its events
	Detail func(s render.Stretch) []string
	// Facts returns the cursor's stretch's labeled values, which the chart lays out in two columns at its text width (render.Facts), a gap
	// under the Detail lines. A chart without facts leaves it nil
	Facts func(s render.Stretch) []render.Fact
	// Empty returns the card's static text while there is nothing to draw, never an error's words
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
	// laid is the last layout: the moments, its room, width and axis inset, and the stretches and rows it made
	laid struct {
		ok             bool
		moments        []render.Moment
		room, w, inset int
		look           theme.ID
		stretches      []render.Stretch
		grain          render.Grain
		rows           [][]render.ChartRun
	}
	// pane has the cursor's stretch detail under the rule, which scrolls on its own beside its scrollbar like a list's detail
	pane detailPane
	// rowsAt is the first visible stretch's view row, and rowsIn is the visible stretch count, which clicks read
	rowsAt, rowsIn int
	// play is the timeline playing from its first stretch to its last: whether it plays, its frame, and a play count, so a stopped play's
	// frames are dropped
	play struct {
		on         bool
		frame, gen int
	}
	// w is the width at the last paint, and railed reports whether the stretches ran past their rows then, beside a scrollbar. grip is the
	// scrollbar's pointer state, and side has the rows laid beside the scrollbar at the last paint.
	w      int
	railed bool
	grip   Grip
	side   render.Scrolled
	turns  *wheel.Wheel
	// introW and introN are the width and the row count that the intro first took at that width, which it keeps while the chart is open
	introW, introN int
	// shot is the last drawn view
	shot chartShot
}

// chartKey has the state a chart's view depends on: the card change count, the size, the axis inset, the theme, the cursor's stretch, the
// first visible stretch, a play's frame, the scrollbar's state and lit part, and the detail's scroll and lit part.
type chartKey struct {
	news        uint64
	w, h, inset int
	look        look
	cursor      int
	top         int
	playing     bool
	frame       int
	railed      bool
	lit         ScrollPart
	room        int
	scroll      int
	paneLit     ScrollPart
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

// Closed runs when the chart leaves its hub, and the intro takes its row count again the next time the chart shows.
func (c *Chart) Closed() tea.Cmd {
	c.introW = 0
	return nil
}

// Contexts returns the chart's own context, the shared contexts and the list keys. The paging keys scroll the detail while it has more lines
// than it shows, like a list's paging keys, and page the stretches otherwise.
func (c *Chart) Contexts() []string {
	var out []string
	if c.spec.Context != "" {
		out = append(out, c.spec.Context)
	}
	out = append(out, c.spec.Shared...)
	if c.pane.overflows() {
		out = append(out, keys.Detail)
	}
	return append(out, keys.List)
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
		if c.pane.act(msg.ID) {
			return c, nil
		}
		c.move(msg.ID)
	case tea.MouseClickMsg:
		if msg.Button != tea.MouseLeft {
			return c, nil
		}
		if c.pane.click(msg.X, msg.Y, c.w, c.env) {
			return c, nil
		}
		if msg.Y < c.rowsAt || msg.Y >= c.rowsAt+c.rowsIn {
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
		pressed := msg.Button == tea.MouseLeft
		if top, held := c.grip.Drag(c.rail(), msg.Y-c.rowsAt, pressed); held {
			c.scrollTo(top)
			return c, nil
		}
		c.pane.drag(msg.Y, pressed, c.env)
	case tea.MouseReleaseMsg:
		c.grip.Release()
		c.pane.release()
	case tea.MouseWheelMsg:
		step := wheelStep(&c.turns, msg)
		if step == 0 {
			return c, nil
		}
		if c.pane.overflows() && c.pane.wheel(msg.Y, step) {
			return c, nil
		}
		if c.railed {
			c.scrollTo(c.top + step)
		} else {
			c.pick(c.cursor + step)
		}
	}
	return c, nil
}

// rail returns the scrollbar beside the visible stretches, capped with their paging keys and lit where the pointer is on it.
func (c *Chart) rail() Scrollbar {
	return c.grip.On(Scrollbar{Height: c.rowsIn, Total: len(c.laid.stretches), Offset: c.top, Visible: c.rowsIn,
		Up: c.env.Keys.First("list.page.up"), Down: c.env.Keys.First("list.page.down")})
}

// onRail reports whether column x lies on the scrollbar's rail beside the stretches at the last paint.
func (c *Chart) onRail(x int) bool { return c.railed && x >= c.w-space.Rail }

// onBar reports whether the cell lies on the scrollbar's rail beside the stretches at the last paint.
func (c *Chart) onBar(x, y int) bool { return y >= c.rowsAt && y < c.rowsAt+c.rowsIn && c.onRail(x) }

// Grabs reports whether a press at the cell grabs the thumb on the scrollbar beside the stretches or beside the detail.
func (c *Chart) Grabs(x, y int) bool {
	if c.onBar(x, y) && c.rail().OnTrack(y-c.rowsAt) {
		return true
	}
	return c.pane.grabs(x, y, c.w, c.env)
}

// Hover lights the part of a scrollbar under the pointer, beside the stretches or beside the detail, and reports whether the lit part
// changed. The view's key has both lit parts, so the chart draws again only then.
func (c *Chart) Hover(x, y int) bool {
	rows := c.grip.Hover(c.rail(), y-c.rowsAt, x >= 0 && c.onBar(x, y))
	detail := c.pane.hover(x, y, c.w, c.env)
	return rows || detail
}

// Wheels reports whether a wheel turn at the cell scrolls an overflowing pane of the chart: its stretches or its detail.
func (c *Chart) Wheels(x, y int) bool {
	return c.railed && y >= c.rowsAt && y < c.rowsAt+c.rowsIn || c.pane.overflows() && c.pane.covers(y)
}

// railClick pages the stretches for a click on a scrollbar cap at row, and grabs the thumb for a click on its track.
func (c *Chart) railClick(row int) {
	switch hit, top := c.grip.Press(c.rail(), row); hit {
	case ScrollPageUp:
		c.move("list.page.up")
	case ScrollPageDown:
		c.move("list.page.down")
	case ScrollJump:
		c.scrollTo(top)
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

// move moves the cursor for a list movement action, up to an older stretch and down to a newer one, by the same steps a list's cursor
// takes: a page is the visible stretch count.
func (c *Chart) move(id string) {
	c.pick(listMove(id, c.cursor, len(c.laid.stretches), c.rowsIn))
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

// lay lays the moments out in stretches that fit the room and in rows that fit the width with the inset beside the axis, again only when
// any of those or the moments changed. The cursor stays on its stretch, otherwise it goes to the newest stretch.
func (c *Chart) lay(moments []render.Moment, room, w, inset int, t theme.Theme) {
	l := &c.laid
	if l.ok && l.room == room && l.w == w && l.inset == inset && l.look == t.ID() && slices.Equal(l.moments, moments) {
		return
	}
	l.ok, l.room, l.w, l.inset, l.look, l.moments = true, room, w, inset, t.ID(), slices.Clone(moments)
	l.stretches, l.grain = render.Stretches(moments, len(c.spec.Series), room, time.Local)
	l.rows = render.Timeline(l.stretches, w, inset, render.ChartGlyphsOf(t))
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

// legend returns the series legend in rows at most tw columns wide, set at the text column: each series' swatch in its color, a blank, its
// name and its moment count, ColumnGap apart. A series that fits a row never breaks over two rows. A series too wide for a row has its
// name wrapped under the name's first column, with the count after the name's last line or under it, and a text column too narrow for the
// swatch and a wide character beside it shows the names without swatches. The rows break where they would with every count as wide as
// the count of all moments, which no series' count passes, so the rows hold still while the counts change.
func (c *Chart) legend(moments []render.Moment, colors []color.Color, tw int, t theme.Theme) []string {
	counts := make([]int, len(c.spec.Series))
	for _, m := range moments {
		if m.Series >= 0 && m.Series < len(counts) {
			counts[m.Series]++
		}
	}
	mark := strings.Repeat(render.ChartGlyphsOf(t).Fill, 2)
	indent := ansi.StringWidth(mark) + 1
	swatched := tw-indent >= textLeast
	if !swatched {
		indent = 0
	}
	room := ansi.StringWidth(lang.Window().Number(len(moments)))
	var rows []string
	row, used := "", 0
	flush := func() {
		if row != "" {
			rows = append(rows, leadPad+row)
		}
		row, used = "", 0
	}
	for i, series := range c.spec.Series {
		swatch := ""
		if swatched {
			swatch = mark
			if colors[i] != nil {
				swatch = render.Paint(lipgloss.NewStyle().Foreground(colors[i]), mark)
			}
			swatch += " "
		}
		count := lang.Window().Number(counts[i])
		part := swatch + series.Name + render.Dim(" "+count, t)
		wide := indent + ansi.StringWidth(series.Name) + 1 + room
		switch {
		case wide > tw:
			flush()
			names := wrapWords(series.Name, max(tw-indent, 1))
			pad := strings.Repeat(" ", indent)
			for k, name := range names {
				lead := pad
				if k == 0 {
					lead = swatch
				}
				names[k] = lead + name
			}
			if last := len(names) - 1; ansi.StringWidth(names[last])+1+room <= tw {
				names[last] += render.Dim(" "+count, t)
			} else {
				names = append(names, pad+render.Dim(count, t))
			}
			for _, name := range names {
				rows = append(rows, leadPad+name)
			}
		case row == "":
			row, used = part, wide
		case used+render.ColumnGap+wide <= tw:
			row += strings.Repeat(" ", render.ColumnGap+used-ansi.StringWidth(row)) + part
			used += render.ColumnGap + wide
		default:
			flush()
			row, used = part, wide
		}
	}
	flush()
	return rows
}

// View returns the chart, drawn again only when the cards' content, the size, the theme, the cursor, the visible stretches or a play's frame
// changed, or after a second.
func (c *Chart) View(w, h int) string {
	if narrow(w) {
		// A pane too narrow for text forgets the last paint's stretches and scrollbar, so no click, grab or wheel turn lands on a row that is
		// not drawn
		c.w, c.rowsIn, c.railed, c.shot.ok = w, 0, false, false
		c.grip.Drop()
		c.pane.hide()
		return blank(h)
	}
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
	return chartKey{news: news.Load(), w: w, h: h, inset: c.env.InsetX(), look: lookOf(t), cursor: c.cursor, top: c.top, playing: c.play.on,
		frame: c.play.frame, railed: c.railed, lit: c.rail().Lit(), room: c.rowsIn, scroll: c.pane.scroll, paneLit: c.pane.lit(c.env)}
}

// chartLeast is the minimum row count for the stretches, and detailLeast is the minimum row count for the detail under the rule.
const chartLeast, detailLeast = 3, 3

// draw returns the chart in a pane w columns wide: the intro, the legend and the scale over the chart, each a gap apart, then the visible
// stretches with the cursor's mark beside its stretch and a scrollbar while they run past their rows, then the running total's trail, and
// under a rule the detail for the cursor's stretch, which scrolls beside its own scrollbar while it runs past its rows. Every block starts
// at the text column.
func (c *Chart) draw(w, h int, t theme.Theme) string {
	c.w = w
	tw, lw := textWidth(w), lineWidth(w)
	inset := c.env.InsetX()
	var moments []render.Moment
	if c.spec.Moments != nil {
		moments = c.spec.Moments()
	}
	var head []string
	if c.spec.Intro != nil {
		for _, line := range c.spec.Intro() {
			for _, part := range wrapWords(line, tw) {
				head = append(head, leadPad+dimmed(part, t))
			}
		}
	}
	if len(head) > 0 {
		head = append(head, gaps()...)
	}
	// The intro keeps its largest row count at this width, so a spec that shortens it anyway never moves the chart under it, and a longer
	// intro shows whole
	c.introW, c.introN = w, heldCount(c.introW == w, c.introN, len(head))
	head = heldRows(head, c.introN)
	if len(moments) == 0 {
		c.laid.ok, c.laid.stretches, c.rowsIn, c.railed = false, nil, 0, false
		c.grip.Drop()
		c.pane.hide()
		empty := lang.T("No events yet.")
		if c.spec.Empty != nil {
			empty = c.spec.Empty()
		}
		view, _ := footed(append(head, strings.Split(emptyView(w, max(h-len(head), 1), empty, t), "\n")...), nil, h, 0)
		return view
	}
	colors := c.colors(t)
	head = append(append(head, c.legend(moments, colors, tw, t)...), gaps()...)
	// The chart takes the rows that the head leaves, less a third of the height for the detail under its rule, and less the trail's row.
	// The scale over the chart keeps the same row count regardless of its dates, so the stretches hold still while its dates change
	keep := 0
	if c.spec.Detail != nil || c.spec.Facts != nil {
		keep = max(h/3, detailLeast) + ruled
	}
	c.lay(moments, max(h-len(head)-scaleRows(tw)-space.Gap-1-keep, chartLeast), tw, inset, t)
	head = append(append(head, c.scale(tw, t)...), gaps()...)
	l := &c.laid
	// A view too short for the head and the first stretches lays the chart out for the rows it needs, taller than the view, and the window
	// around the chart scrolls it, so no stretch is out of reach at any size
	if least := min(chartLeast, len(l.stretches)); h-len(head) < least {
		h = len(head) + least
	}
	// A pane too short for the rows the stretches were laid out in shows the rows that fit, so the scrollbar and the clicks cover only rows
	// on screen
	shown := min(l.room, len(l.stretches), max(h-len(head), 0))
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
			margin = markLead(t.Glyphs.Cursor, func(s string) string { return render.Warm(s, t) })
		}
		rows = append(rows, render.Fit(margin+painted[i], lw))
	}
	c.railed = len(l.stretches) > shown
	if !c.railed {
		c.grip.Drop()
	} else {
		rows = c.side.Lay(c.rail(), rows, w, t)
	}
	out = append(out, rows...)
	// The trail's row stays blank until a play shows every stretch, so nothing under it moves
	if len(painted) > len(l.stretches) {
		trail := ""
		if visible == len(l.stretches) {
			trail = render.Fit(leadPad+painted[len(painted)-1], lw)
		}
		out = append(out, trail)
	}
	// The detail has the rows under the chart less its rule, and a stretch without a free row gets neither a rule nor any room
	s, ok := c.Stretch()
	rest := h - len(out) - ruled
	if ok && (c.spec.Detail != nil || c.spec.Facts != nil) && rest > 0 {
		var detail []string
		if c.spec.Detail != nil {
			detail = c.spec.Detail(s)
		}
		if c.spec.Facts != nil {
			detail = render.Blocks(detail, render.Facts(c.spec.Facts(s), tw, t))
		}
		out = append(append(append(out, gaps()...), render.Divider(w, t)), gaps()...)
		out = append(out, strings.Split(c.pane.view(detail, c.cursor, len(out), rest, w, c.env), "\n")...)
	} else {
		c.pane.hide()
	}
	view, _ := footed(out, nil, h, 0)
	return view
}

// scaleRows returns the rows that the chart keeps for its scale at text width tw: as many as the longest grain's text without its days
// wraps to, and one at least. The scale shows its days only on one row, so the rows stay the same while the days change.
func scaleRows(tw int) int {
	n := 1
	for _, grain := range []render.Grain{render.Daily, render.Weekly, render.Monthly, render.Yearly} {
		n = max(n, len(wrapWords(grainOf(grain), tw)))
	}
	return n
}

// scale returns the chart's scale in scaleRows rows at most tw columns wide, set at the text column: its grain and the days it spans on one
// row. A text too long for one row leaves out the days, which the stretches' labels show, and wraps.
func (c *Chart) scale(tw int, t theme.Theme) []string {
	rows := make([]string, scaleRows(tw))
	l := &c.laid
	if len(l.stretches) == 0 {
		return rows
	}
	first, last := l.stretches[0].Start, l.stretches[len(l.stretches)-1].End.Add(-time.Second)
	parts := []string{scaleOf(l.grain, first, last)}
	if ansi.StringWidth(parts[0]) > tw {
		parts = wrapWords(grainOf(l.grain), tw)
	}
	for k, part := range parts {
		if k < len(rows) {
			rows[k] = leadPad + render.Dim(part, t)
		}
	}
	return rows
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

// grainOf returns the chart's grain without the days it spans, in the window's language.
func grainOf(grain render.Grain) string {
	switch grain {
	case render.Weekly:
		return lang.T("One row a week.")
	case render.Monthly:
		return lang.T("One row a month.")
	case render.Yearly:
		return lang.T("One row a year.")
	}
	return lang.T("One row a day.")
}
