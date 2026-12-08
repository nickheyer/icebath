package cards

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/field"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Scrollbar is the scrollbar that render draws beside scrolling content, in the rail's last column at a pane's right edge.
type Scrollbar = render.Scrollbar

// ScrollHit is the request that a click on a scrollbar makes.
type ScrollHit = render.ScrollHit

// ScrollPart is a part of a scrollbar, which lights while the pointer is on it.
type ScrollPart = render.ScrollPart

// Grip is a scrollbar's pointer state, which every scrolling pane keeps beside its bar.
type Grip = render.Grip

const (
	ScrollNone     = render.ScrollNone
	ScrollPageUp   = render.ScrollPageUp
	ScrollPageDown = render.ScrollPageDown
	ScrollJump     = render.ScrollJump
)

// detailPane has the wrapped lines under a table, which scroll on their own beside a scrollbar capped with the detail keys.
type detailPane struct {
	scroll int
	owner  int
	top    int
	rows   int
	total  int
	// grip is the scrollbar's pointer state: the part under the pointer and the thumb held through a drag
	grip render.Grip
	// said is the last shown detail, saidW its wrapping width and body its wrapped lines, kept while the detail and the width stay the same
	saidOK bool
	said   []string
	saidW  int
	body   []string
	// side has the pane's rows laid beside its scrollbar at the last paint
	side render.Scrolled
}

// by scrolls the pane by n lines, staying within its lines.
func (d *detailPane) by(n int) {
	d.scroll = min(max(d.scroll+n, 0), max(d.total-d.rows, 0))
}

// hide gives the pane zero rows, for a view without a detail, and drops the pointer's light and the held thumb.
func (d *detailPane) hide() {
	d.rows, d.total = 0, 0
	d.grip.Drop()
}

// overflows reports whether the pane has more lines than it shows.
func (d *detailPane) overflows() bool { return d.total > d.rows }

// gutter returns the pane's scrollbar, capped with the pane's paging keys and lit where the pointer is on it.
func (d *detailPane) gutter(env *Env) Scrollbar {
	return d.grip.On(Scrollbar{Height: d.rows, Total: d.total, Offset: d.scroll, Visible: d.rows, Up: env.Keys.First("detail.scroll.up"),
		Down: env.Keys.First("detail.scroll.down")})
}

// lit returns the lit part on the pane's scrollbar, which the views that show the pane keep in their cache keys.
func (d *detailPane) lit(env *Env) ScrollPart { return d.gutter(env).Lit() }

// wrap returns the lines of a detail wrapped to the text width of a pane w columns wide, each set at the pane's text column. Tabs become
// blanks first, because a tab has no width until the terminal draws it and would push the text past its column.
func (d *detailPane) wrap(lines []string, w int) []string {
	src := lines
	if len(lines) > 1 && slices.ContainsFunc(lines, func(s string) bool { return strings.Contains(s, "\x1b[") }) {
		src = render.Carry(slices.Clone(lines))
	}
	var body []string
	for _, line := range src {
		for _, part := range strings.Split(render.Wrap(render.Untab(line), textWidth(w)), "\n") {
			body = append(body, leadPad+part)
		}
	}
	return body
}

// view returns the pane's lines for row owner, placed top rows down and rows tall, beside a scrollbar while they run past the rows.
func (d *detailPane) view(lines []string, owner, top, rows, w int, env *Env) string {
	if owner != d.owner {
		d.scroll, d.owner = 0, owner
	}
	if !d.saidOK || w != d.saidW || !slices.Equal(lines, d.said) {
		d.saidOK, d.said, d.saidW, d.body = true, slices.Clone(lines), w, d.wrap(lines, w)
	}
	body := d.body
	d.top, d.rows, d.total = top, max(rows, 0), len(body)
	d.by(0)
	shown := body[min(d.scroll, len(body)):]
	shown = shown[:min(len(shown), d.rows)]
	if d.rows > 0 && d.overflows() {
		return strings.Join(d.side.Lay(d.gutter(env), shown, w, env.Theme), "\n")
	}
	return strings.Join(shown, "\n")
}

// act runs a detail scroll action and reports whether the action was one.
func (d *detailPane) act(id string) bool {
	switch id {
	case "detail.scroll.down":
		d.by(max(d.rows-1, 1))
	case "detail.scroll.up":
		d.by(-max(d.rows-1, 1))
	default:
		return false
	}
	return true
}

// onBar reports whether the cell lies on the pane's scrollbar rail while the pane's lines run past its rows.
func (d *detailPane) onBar(x, y, w int) bool {
	row := y - d.top
	return d.rows > 0 && d.overflows() && row >= 0 && row < d.rows && x >= w-space.Rail
}

// grabs reports whether a press at the cell grabs the scrollbar.
func (d *detailPane) grabs(x, y, w int, env *Env) bool {
	return d.onBar(x, y, w) && d.gutter(env).OnTrack(y-d.top)
}

// click pages for a click on a cap and grabs the thumb for a click on the track. It reports whether the click landed in the pane.
func (d *detailPane) click(x, y, w int, env *Env) bool {
	if !d.covers(y) {
		return false
	}
	if d.onBar(x, y, w) {
		switch hit, top := d.grip.Press(d.gutter(env), y-d.top); hit {
		case ScrollPageUp:
			d.by(-max(d.rows-1, 1))
		case ScrollPageDown:
			d.by(max(d.rows-1, 1))
		case ScrollJump:
			d.scroll = top
		}
	}
	return true
}

// drag follows a thumb drag to row y, wherever the pointer is, and reports whether a drag is active. pressed is false when the pointer
// moved with no button down, and then the thumb is released.
func (d *detailPane) drag(y int, pressed bool, env *Env) bool {
	top, held := d.grip.Drag(d.gutter(env), y-d.top, pressed)
	if held {
		d.scroll = top
	}
	return held
}

// release releases the thumb and reports whether it was held.
func (d *detailPane) release() bool { return d.grip.Release() }

// hover puts the pointer on the cell, which lights the part of the scrollbar under it, and reports whether the lit part changed.
func (d *detailPane) hover(x, y, w int, env *Env) bool {
	return d.grip.Hover(d.gutter(env), y-d.top, d.onBar(x, y, w))
}

// wheel scrolls by n for a wheel turn at row y and reports whether the wheel was over the pane.
func (d *detailPane) wheel(y, n int) bool {
	if !d.covers(y) {
		return false
	}
	d.by(n)
	return true
}

// covers reports whether row y falls on the pane at the last paint.
func (d *detailPane) covers(y int) bool {
	return d.rows > 0 && y >= d.top && y < d.top+d.rows
}

// searchBar is the filter row: a glyph, the query edited with the keys that every field shares, a cursor while it takes typing, and a count
// at the right.
type searchBar struct {
	in     *field.Field
	active bool
	// pinned bars always take typing once opened, like a pick list's bar
	pinned bool
	// room is the query's width in the last view, where its caret was placed
	room int
}

// input returns the bar's field, made on first use.
func (b *searchBar) input() *field.Field {
	if b.in == nil {
		b.in = field.New("")
	}
	return b.in
}

// Open makes the bar take typing and keeps its current query.
func (b *searchBar) Open() { b.active = true }

// Accept keeps the query and stops taking typing, except in a pinned bar.
func (b *searchBar) Accept() { b.active = b.active && b.pinned }

// Close drops the query and stops taking typing, except in a pinned bar.
func (b *searchBar) Close() {
	b.active = b.active && b.pinned
	b.in = nil
}

// Active reports whether the bar takes typing.
func (b *searchBar) Active() bool { return b.active }

// Shown reports whether the bar is open: while it takes typing or has a query.
func (b *searchBar) Shown() bool { return b.active || b.Query() != "" }

// Toggle opens the bar for typing, or closes it and drops its query when it is open.
func (b *searchBar) Toggle() {
	if b.Shown() {
		b.Close()
		return
	}
	b.Open()
}

// Contexts returns the keymap contexts while the bar takes typing. The toggle key closes the bar until the first character, and the field
// keys come last.
func (b *searchBar) Contexts() []string {
	if b.Query() == "" && !b.pinned {
		return []string{keys.Search, keys.Filter, keys.Text}
	}
	return []string{keys.Search, keys.Text}
}

// Query returns the search text.
func (b *searchBar) Query() string {
	if b.in == nil {
		return ""
	}
	return b.in.Value()
}

// Action runs an editing action on the query and reports whether the query changed, with the command that the action needs.
func (b *searchBar) Action(id string) (bool, tea.Cmd) {
	before := b.Query()
	cmd, _ := b.input().Action(id)
	return b.Query() != before, cmd
}

// Take adds typed or pasted text to the query and reports whether the query changed.
func (b *searchBar) Take(msg tea.Msg) bool { return b.input().Take(msg) }

// CursorX returns the column the terminal cursor sits at in the bar: the caret in the query, which starts at the pane's text column.
func (b *searchBar) CursorX() int {
	_, caret := b.input().Line(max(b.room, 1))
	return space.Lead + caret
}

// View returns the bar's row in a pane w columns wide: the search glyph in the mark column, what was typed at the text column, and the count
// ending at the last text column, a column gap after the room for what was typed. The typed text keeps room for a count room columns wide
// whether or not a count shows, so the text never moves when the count comes, goes or changes length. A text column too narrow for the
// count and a typed character leaves the count out, and the typed text takes the full text column. While it takes typing and its list
// has the keys, it is lit as wide as a highlighted row, with a blank after the count inside the light.
func (b *searchBar) View(w int, count string, room int, keyed bool, t theme.Theme) string {
	base := lipgloss.NewStyle()
	lit := b.active && keyed
	if lit {
		base = base.Background(t.Ghost)
	}
	tw := textWidth(w)
	right, rw := "", max(room, ansi.StringWidth(count))
	if rw > 0 {
		rw += render.ColumnGap
	}
	if tw-rw < textLeast {
		rw, count = 0, ""
	}
	if count != "" {
		right = base.Foreground(t.TextDim).Render(count)
	}
	b.room = max(tw-rw, 1)
	query, _ := b.input().Line(b.room)
	mark := t.TextDim
	if lit || b.Query() != "" {
		mark = t.Accent
	}
	glyph := markLead(t.Glyphs.Search, func(s string) string { return base.Foreground(mark).Render(s) })
	pad := max(tw-ansi.StringWidth(query)-ansi.StringWidth(count), 0)
	return glyph + base.Foreground(t.Text).Render(query) + base.Render(strings.Repeat(" ", pad)) + right + base.Render(edgePad)
}

// Type puts text into the query as if typed, with line breaks folded into spaces.
func (b *searchBar) Type(text string) { b.input().Insert(text) }
