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

// ChartSeries defines a named data series and its theme color lookup.
type ChartSeries struct {
	Name  string
	Color func(t theme.Theme) color.Color
}

// ChartSpec configures a timeline chart card with stacked series bars, cursor navigation, and stretch detail panes.
type ChartSpec struct {
	Title, Glyph, Key string
	// Context is the chart's primary keymap context; Shared lists additional active contexts.
	Context string
	Shared  []string
	// Series defines the event series in bar stacking order.
	Series []ChartSeries
	// Moments returns events to bucket into timeline stretches; re-read on content changes or once per second.
	Moments func() []render.Moment
	// Intro returns static header lines displayed above the legend; its row count at a given width is preserved while open.
	Intro func() []string
	// Detail returns lines shown below the chart for the selected stretch.
	Detail func(s render.Stretch) []string
	// Facts returns labeled key-value metadata for the selected stretch, rendered in two columns below Detail.
	Facts func(s render.Stretch) []render.Fact
	// Empty returns static placeholder text when no events exist (never error details).
	Empty func() string
	// Actions maps action IDs to handlers; Free marks actions that work without a selected stretch.
	Actions map[string]func(c *Chart, s render.Stretch) tea.Cmd
	Free    map[string]bool
	// Primary is the action invoked when clicking the selected stretch.
	Primary string
	// Hints returns footer action hints for the selected stretch (or nil when empty).
	Hints func(c *Chart, s *render.Stretch) []wm.Hint
}

// Chart is a timeline chart card with a series legend and stretch detail pane.
type Chart struct {
	env  *Env
	spec ChartSpec
	// at tracks the selected stretch start time across layout updates; zero selects the newest stretch.
	at     time.Time
	cursor int
	// top is the index of the first visible stretch.
	top int
	// laid caches the most recent timeline bucketing and row layout.
	laid struct {
		ok             bool
		moments        []render.Moment
		room, w, inset int
		look           theme.ID
		stretches      []render.Stretch
		grain          render.Grain
		rows           [][]render.ChartRun
	}
	// pane renders the scrollable stretch detail section below the divider.
	pane detailPane
	// rowsAt and rowsIn track the visible stretch row bounds for mouse hit testing.
	rowsAt, rowsIn int
	// play tracks timeline playback animation state and generation to ignore stale frames.
	play struct {
		on         bool
		frame, gen int
	}
	// w, railed, grip, and side track the last painted width and stretch scrollbar state.
	w      int
	railed bool
	grip   Grip
	side   render.Scrolled
	turns  *wheel.Wheel
	// introW and introN lock the intro height at the current width while open.
	introW, introN int
	// shot caches the last rendered chart view.
	shot chartShot
}

// chartKey captures every input that affects the rendered chart output.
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

// chartShot caches a rendered chart view for up to one second while chartKey matches.
type chartShot struct {
	ok   bool
	key  chartKey
	at   time.Time
	view string
}

// chartFrames and chartFPS configure timeline playback duration and frame rate.
const (
	chartFrames = 42
	chartFPS    = 12
)

// chartFrame delivers an animation tick to a specific Chart instance.
type chartFrame struct {
	chart      *Chart
	gen, frame int
}

func (f chartFrame) Addressee() wm.Card { return f.chart }

// Play animates the timeline from oldest to newest stretch; any key or action stops playback.
func (c *Chart) Play() tea.Cmd {
	c.play.gen++
	c.play.on, c.play.frame = true, 0
	return c.tick(c.play.gen, 1)
}

// tick schedules the next playback frame.
func (c *Chart) tick(gen, frame int) tea.Cmd {
	return tea.Tick(time.Second/chartFPS, func(time.Time) tea.Msg { return chartFrame{chart: c, gen: gen, frame: frame} })
}

// shown returns the number of stretches visible at the current playback frame.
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

// Sweeps returns the text of row y: a stretch row's from past its mark column to short of the scrollbar rail, a detail row's short
// of the detail pane's rail while it scrolls, and any other row's whole.
func (c *Chart) Sweeps(y int, spans []wm.Span) []wm.Span {
	switch {
	case y >= c.rowsAt && y < c.rowsAt+c.rowsIn:
		return append(spans, wm.Span{From: len(leadPad), To: lineWidth(c.w)})
	case c.pane.railed(y):
		return append(spans, wm.Span{From: 0, To: lineWidth(c.w)})
	}
	return append(spans, allText)
}
func (c *Chart) Init() tea.Cmd { return nil }

// Retitle updates the chart title displayed in its hub breadcrumb trail.
func (c *Chart) Retitle(title string) { c.spec.Title = title }

// Closed resets the locked intro row count when the chart leaves its hub.
func (c *Chart) Closed() tea.Cmd {
	c.introW = 0
	return nil
}

// Contexts returns active keymap contexts, enabling detail paging keys only when the detail pane overflows.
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

// Stretch returns the stretch under the cursor, or false if none is selected.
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

// Status returns the cursor position or playback progress summary.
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

// rail returns the scrollbar state for the visible stretch rows.
func (c *Chart) rail() Scrollbar {
	return c.grip.On(Scrollbar{Height: c.rowsIn, Total: len(c.laid.stretches), Offset: c.top, Visible: c.rowsIn,
		Up: c.env.Keys.First("list.page.up"), Down: c.env.Keys.First("list.page.down")})
}

// onRail reports whether column x is on the stretch scrollbar rail.
func (c *Chart) onRail(x int) bool { return c.railed && x >= c.w-space.Rail }

// onBar reports whether cell (x, y) is on the stretch scrollbar.
func (c *Chart) onBar(x, y int) bool { return y >= c.rowsAt && y < c.rowsAt+c.rowsIn && c.onRail(x) }

// Grabs reports whether pressing (x, y) grabs either the stretch or detail scrollbar thumb.
func (c *Chart) Grabs(x, y int) bool {
	if c.onBar(x, y) && c.rail().OnTrack(y-c.rowsAt) {
		return true
	}
	return c.pane.grabs(x, y, c.w, c.env)
}

// Hover updates scrollbar hover state and reports whether the hovered part changed.
func (c *Chart) Hover(x, y int) bool {
	rows := c.grip.Hover(c.rail(), y-c.rowsAt, x >= 0 && c.onBar(x, y))
	detail := c.pane.hover(x, y, c.w, c.env)
	return rows || detail
}

// Wheels reports whether wheel scrolling at (x, y) scrolls the stretches or detail pane.
func (c *Chart) Wheels(x, y int) bool {
	return c.railed && y >= c.rowsAt && y < c.rowsAt+c.rowsIn || c.pane.overflows() && c.pane.covers(y)
}

// railClick handles clicks on the stretch scrollbar caps or track.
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

// scrollTo moves the first visible stretch to top and clamps the cursor into view.
func (c *Chart) scrollTo(top int) {
	c.top = min(max(top, 0), max(len(c.laid.stretches)-c.rowsIn, 0))
	switch {
	case c.cursor < c.top:
		c.pick(c.top)
	case c.cursor >= c.top+c.rowsIn:
		c.pick(c.top + c.rowsIn - 1)
	}
}

// move updates the cursor using standard list movement actions.
func (c *Chart) move(id string) {
	c.pick(listMove(id, c.cursor, len(c.laid.stretches), c.rowsIn))
}

// pick moves the cursor to stretch index i, clamped to valid bounds.
func (c *Chart) pick(i int) {
	if len(c.laid.stretches) == 0 {
		return
	}
	c.cursor = min(max(i, 0), len(c.laid.stretches)-1)
	c.at = c.laid.stretches[c.cursor].Start
}

// colors resolves series foreground colors from theme t.
func (c *Chart) colors(t theme.Theme) []color.Color {
	out := make([]color.Color, len(c.spec.Series))
	for i, series := range c.spec.Series {
		if series.Color != nil {
			out[i] = series.Color(t)
		}
	}
	return out
}

// lay recomputes timeline stretches and rows when inputs or moments change, preserving cursor position by timestamp.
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

// legend formats series color swatches, names, and total counts across rows up to tw columns wide.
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

// View renders the chart, reusing the cached output for up to one second if state is unchanged.
func (c *Chart) View(w, h int) string {
	if narrow(w) {
		// Clear cached layout bounds on narrow panes so mouse events cannot hit hidden rows.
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

// key builds the cache key for the current chart state.
func (c *Chart) key(w, h int, t theme.Theme) chartKey {
	return chartKey{news: news.Load(), w: w, h: h, inset: c.env.InsetX(), look: lookOf(t), cursor: c.cursor, top: c.top, playing: c.play.on,
		frame: c.play.frame, railed: c.railed, lit: c.rail().Lit(), room: c.rowsIn, scroll: c.pane.scroll, paneLit: c.pane.lit(c.env)}
}

// chartLeast and detailLeast set minimum row counts for stretches and detail panes.
const chartLeast, detailLeast = 3, 3

// draw renders the intro, legend, scale, visible stretch rows with scrollbar, running total trail, and detail pane.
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
	// Preserve the largest intro row count seen at this width to prevent layout shifts.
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
	// Reserve space for detail and trail rows; scale height stays constant across date updates.
	keep := 0
	if c.spec.Detail != nil || c.spec.Facts != nil {
		keep = max(h/3, detailLeast) + ruled
	}
	c.lay(moments, max(h-len(head)-scaleRows(tw)-space.Gap-1-keep, chartLeast), tw, inset, t)
	head = append(append(head, c.scale(tw, t)...), gaps()...)
	l := &c.laid
	// Expand height when needed so minimum stretch rows remain reachable via outer scrolling.
	if least := min(chartLeast, len(l.stretches)); h-len(head) < least {
		h = len(head) + least
	}
	// Clamp shown rows to available viewport height for accurate hit testing.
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
	// Leave future stretches blank during playback animation.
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
	// Leave the running total trail blank until playback reveals all stretches.
	if len(painted) > len(l.stretches) {
		trail := ""
		if visible == len(l.stretches) {
			trail = render.Fit(leadPad+painted[len(painted)-1], lw)
		}
		out = append(out, trail)
	}
	// Render the detail pane below a divider when space allows.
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

// scaleRows returns the fixed row count reserved for the time scale label at width tw.
func scaleRows(tw int) int {
	n := 1
	for _, grain := range []render.Grain{render.Daily, render.Weekly, render.Monthly, render.Yearly} {
		n = max(n, len(wrapWords(grainOf(grain), tw)))
	}
	return n
}

// scale formats the time granularity and spanned date range, falling back to granularity alone on narrow widths.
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

// scaleOf returns the localized time granularity and date range label.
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

// grainOf returns the localized time granularity label without dates.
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
