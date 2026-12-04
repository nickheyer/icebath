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
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// One series of a chart: what it is called and the color of its bars in a theme
type ChartSeries struct {
	Name  string
	Color func(t theme.Theme) color.Color
}

// Chart a caller describes: things that happened, each on a series, drawn as a timeline of stretches of time, one row each, oldest first,
// its bars the count of each series in it. The cursor moves along the stretches, older up and newer down, and the actions of the spec
// run on the stretch under it
type ChartSpec struct {
	Title, Glyph, Key string
	// Keymap context of its own actions, and contexts in force besides it, such as the rows of a dialog
	Context string
	Shared  []string
	// Series the moments count in, in the order their bars stack
	Series []ChartSeries
	// Moments drawn, read on every paint, the stretches laid out again only once they changed
	Moments func() []render.Moment
	// Lines over the legend, such as what the chart shows
	Intro func() []string
	// Lines under the chart of the stretch under the cursor, such as what happened in it
	Detail func(s render.Stretch) []string
	// What the card says while there is nothing to draw
	Empty func() string
	// Actions on the stretch under the cursor, and those of them that need none, such as reading again
	Actions map[string]func(c *Chart, s render.Stretch) tea.Cmd
	Free    map[string]bool
	// Action a click on the stretch under the cursor runs
	Primary string
	// Buttons for the stretch under the cursor, nil while there is none
	Hints func(c *Chart, s *render.Stretch) []wm.Hint
}

// Card of a timeline chart, its legend over it and what the stretch under the cursor holds under it
type Chart struct {
	env  *Env
	spec ChartSpec
	// Stretch under the cursor by its first moment, kept while the stretches are laid out again. Zero for the newest
	at     time.Time
	cursor int
	// First stretch in view
	top int
	// What was laid out last: the moments, the room and width they were laid out for and the stretches and rows they made
	laid struct {
		ok        bool
		moments   []render.Moment
		room, w   int
		look      theme.ID
		stretches []render.Stretch
		grain     render.Grain
		rows      [][]render.ChartRun
	}
	// Row of the view the first stretch in view was drawn on, and how many stretches were in view, which a click reads
	rowsAt, rowsIn int
	// The timeline played from its first stretch to its last: whether it plays, the frame it is at, and a count of plays so the frames of
	// one stopped are dropped
	play struct {
		on         bool
		frame, gen int
	}
}

// Frames of a play of the timeline, and how many a second
const (
	chartFrames = 42
	chartFPS    = 12
)

// Next frame of a play of a chart, for that chart alone
type chartFrame struct {
	chart      *Chart
	gen, frame int
}

func (f chartFrame) Addressee() wm.Card { return f.chart }

// Plays the timeline from its first stretch to its last, as it was learned, each stretch shown in turn. Any key stops it at its end
func (c *Chart) Play() tea.Cmd {
	c.play.gen++
	c.play.on, c.play.frame = true, 0
	return c.tick(c.play.gen, 1)
}

// The frame of the play after a pause
func (c *Chart) tick(gen, frame int) tea.Cmd {
	return tea.Tick(time.Second/chartFPS, func(time.Time) tea.Msg { return chartFrame{chart: c, gen: gen, frame: frame} })
}

// Stretches a play shows at its frame, all of them while none plays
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

// Names the chart again, as its hub then names it in its trail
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
		picked := c.top + msg.Y - c.rowsAt
		if picked == c.cursor && c.spec.Primary != "" {
			if fn, ok := c.spec.Actions[c.spec.Primary]; ok {
				Stir()
				s, _ := c.Stretch()
				return c, fn(c, s)
			}
		}
		c.pick(picked)
	case tea.MouseWheelMsg:
		if msg.Button == tea.MouseWheelUp {
			c.move("list.up")
		} else {
			c.move("list.down")
		}
	}
	return c, nil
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

// Colors of the series in the theme
func (c *Chart) colors(t theme.Theme) []color.Color {
	out := make([]color.Color, len(c.spec.Series))
	for i, series := range c.spec.Series {
		if series.Color != nil {
			out[i] = series.Color(t)
		}
	}
	return out
}

// Lays the moments out in stretches that fit the room and rows that fit the width, again only once either or the moments changed; the
// cursor stays on the stretch it was on, otherwise goes to the newest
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

// Legend of the series: each one's mark in its color, its name and how many moments it holds
func (c *Chart) legend(moments []render.Moment, colors []color.Color, t theme.Theme) string {
	counts := make([]int, len(c.spec.Series))
	for _, m := range moments {
		if m.Series >= 0 && m.Series < len(counts) {
			counts[m.Series]++
		}
	}
	mark := strings.Repeat(render.ChartGlyphsOf(t).Fill, 2)
	var parts []string
	for i, series := range c.spec.Series {
		swatch := mark
		if colors[i] != nil {
			swatch = render.Paint(lipgloss.NewStyle().Foreground(colors[i]), mark)
		}
		parts = append(parts, swatch+" "+series.Name+render.Dim(" "+lang.Window().Number(counts[i]), t))
	}
	return strings.Join(parts, "   ")
}

// The intro, the legend and the scale over the chart, the stretches in view with the cursor beside its own, the trail of what happened
// in all, and under it what the stretch under the cursor holds
func (c *Chart) View(w, h int) string {
	t := c.env.Theme
	var moments []render.Moment
	if c.spec.Moments != nil {
		moments = c.spec.Moments()
	}
	var head []string
	if c.spec.Intro != nil {
		for _, line := range c.spec.Intro() {
			head = append(head, wrapWords(line, max(w, 8))...)
		}
	}
	if len(moments) == 0 {
		c.laid.ok, c.laid.stretches, c.rowsIn = false, nil, 0
		empty := lang.T("Nothing happened yet.")
		if c.spec.Empty != nil {
			empty = c.spec.Empty()
		}
		head = append(head, "")
		head = append(head, wrapWords(render.Dim(empty, t), max(w, 8))...)
		return strings.Join(head[:min(len(head), max(h, 1))], "\n")
	}
	colors := c.colors(t)
	head = append(head, c.legend(moments, colors, t))
	scale := len(head)
	head = append(head, "", "")
	// The chart takes what the head leaves above a third of the height kept for what the stretch under the cursor holds
	keep := max(h/3, 3)
	room := max(h-len(head)-keep-1, 3)
	c.lay(moments, room, max(w-2, 8), t)
	l := &c.laid
	if len(l.stretches) > 0 {
		first, last := l.stretches[0].Start, l.stretches[len(l.stretches)-1].End.Add(-time.Second)
		head[scale] = render.Dim(scaleOf(l.grain, first, last), t)
	}
	shown := min(room, len(l.stretches))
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
	// A play shows the stretches up to its frame, the rows of those to come left blank
	visible := c.shown(len(l.stretches))
	for i := c.top; i < c.top+shown; i++ {
		if i >= visible {
			out = append(out, "")
			continue
		}
		margin := "  "
		if i == c.cursor && !c.play.on {
			margin = render.Warm(t.Glyphs.Bar, t) + " "
		}
		out = append(out, ansi.Truncate(margin+painted[i], w, ""))
	}
	if len(painted) > len(l.stretches) && visible == len(l.stretches) {
		out = append(out, ansi.Truncate("  "+painted[len(painted)-1], w, ""))
	}
	if s, ok := c.Stretch(); ok && c.spec.Detail != nil {
		out = append(out, "")
		for _, line := range c.spec.Detail(s) {
			out = append(out, wrapWords(line, max(w, 8))...)
		}
	}
	if len(out) > h {
		out = out[:max(h, 1)]
	}
	return strings.Join(out, "\n")
}

// What one row of the chart stands for and the days it spans, in the window's language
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
