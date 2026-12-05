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
	// held is one past the thumb row held through a drag, and zero between drags
	held int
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

// hide gives the pane zero rows, for a view without a detail.
func (d *detailPane) hide() { d.rows, d.total = 0, 0 }

// overflows reports whether the pane has more lines than it shows.
func (d *detailPane) overflows() bool { return d.total > d.rows }

// gutter returns the pane's scrollbar, capped with the pane's paging keys.
func (d *detailPane) gutter(env *Env) Scrollbar {
	return Scrollbar{Height: d.rows, Total: d.total, Offset: d.scroll, Visible: d.rows, Up: env.Keys.First("detail.scroll.up"),
		Down: env.Keys.First("detail.scroll.down")}
}

// wrap returns the lines of a detail wrapped to the text width of a pane w columns wide, each set at the pane's text column.
func (d *detailPane) wrap(lines []string, w int) []string {
	var body []string
	for _, line := range lines {
		for _, part := range strings.Split(render.Wrap(line, textWidth(w)), "\n") {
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

// onBar reports whether the cell lies on the pane's scrollbar rail.
func (d *detailPane) onBar(x, y, w int) bool {
	row := y - d.top
	return d.rows > 0 && row >= 0 && row < d.rows && x >= w-space.Rail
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
	row := y - d.top
	if d.onBar(x, y, w) {
		g := d.gutter(env)
		switch hit, _ := g.Hit(row); hit {
		case ScrollPageUp:
			d.by(-max(d.rows-1, 1))
		case ScrollPageDown:
			d.by(max(d.rows-1, 1))
		case ScrollJump:
			d.held = g.Grab(row) + 1
			d.scroll = g.DragTo(row, d.held-1)
		}
	}
	return true
}

// drag follows a thumb drag to row y and reports whether a drag is active.
func (d *detailPane) drag(y int, env *Env) bool {
	if d.held <= 0 {
		return false
	}
	d.scroll = d.gutter(env).DragTo(y-d.top, d.held-1)
	return true
}

// release releases the thumb.
func (d *detailPane) release() { d.held = 0 }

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
// ending at the last text column. While it takes typing and its list has the keys, it is lit from the mark column to the last text column.
func (b *searchBar) View(w int, count string, keyed bool, t theme.Theme) string {
	base := lipgloss.NewStyle()
	lit := b.active && keyed
	if lit {
		base = base.Background(t.Ghost)
	}
	lw := lineWidth(w)
	right, rw := "", ansi.StringWidth(count)
	if count != "" {
		right = base.Foreground(t.TextDim).Render(count)
		rw++
	}
	b.room = max(lw-space.Lead-rw, 1)
	query, _ := b.input().Line(b.room)
	mark := t.TextDim
	if lit || b.Query() != "" {
		mark = t.Accent
	}
	glyph := padRight(t.Glyphs.Search, space.Lead)
	left := base.Foreground(mark).Render(glyph) + base.Foreground(t.Text).Render(query)
	if pad := lw - ansi.StringWidth(left) - ansi.StringWidth(count); pad >= 0 {
		return left + base.Render(strings.Repeat(" ", pad)) + right
	}
	return render.Fit(left, lw, t)
}

// Type puts text into the query as if typed, with line breaks folded into spaces.
func (b *searchBar) Type(text string) { b.input().Insert(text) }
