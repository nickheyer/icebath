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
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Scrollbar beside content that scrolls, the one render draws for every card, in the last of ScrollbarWidth columns or more
type Scrollbar = render.Scrollbar

// What a click on a scrollbar asks for
type ScrollHit = render.ScrollHit

const (
	ScrollNone     = render.ScrollNone
	ScrollPageUp   = render.ScrollPageUp
	ScrollPageDown = render.ScrollPageDown
	ScrollJump     = render.ScrollJump
)

// Wrapped lines under a table that scroll on their own beside a scrollbar capped with the detail keys
type detailPane struct {
	scroll int
	owner  int
	top    int
	rows   int
	total  int
	// One past the row of the thumb held through a drag, zero between drags
	held int
	// Detail last shown and the width it was wrapped at, with the lines it wrapped to, kept while the detail and the width stay the same
	saidOK bool
	said   []string
	saidW  int
	body   []string
	// Rows of the pane as last laid beside its scrollbar
	side render.Scrolled
}

// Moves the pane by n lines, kept inside its lines
func (d *detailPane) by(n int) {
	d.scroll = min(max(d.scroll+n, 0), max(d.total-d.rows, 0))
}

// Takes no rows, for a view that shows no detail
func (d *detailPane) hide() { d.rows, d.total = 0, 0 }

// Reports whether the pane holds more lines than it shows
func (d *detailPane) overflows() bool { return d.total > d.rows }

// Scrollbar of the pane capped with the keys that page it
func (d *detailPane) gutter(env *Env) Scrollbar {
	return Scrollbar{Height: d.rows, Total: d.total, Offset: d.scroll, Visible: d.rows, Up: env.Keys.First("detail.scroll.up"),
		Down: env.Keys.First("detail.scroll.down")}
}

// Lines of a detail wrapped to fit the pane at width w beside its scrollbar
func (d *detailPane) wrap(lines []string, w int) []string {
	bw := w
	if w >= ScrollbarWidth {
		bw = w - 2
	}
	var body []string
	for _, line := range lines {
		for _, part := range strings.Split(render.Wrap(line, max(bw-2, 1)), "\n") {
			body = append(body, "  "+part)
		}
	}
	return body
}

// Lines of the pane for row owner placed top rows down and rows tall, wrapped to fit beside the scrollbar
func (d *detailPane) view(lines []string, owner, top, rows, w int, env *Env) string {
	if owner != d.owner {
		d.scroll, d.owner = 0, owner
	}
	bw := w
	if w >= ScrollbarWidth {
		bw = w - 2
	}
	if !d.saidOK || w != d.saidW || !slices.Equal(lines, d.said) {
		d.saidOK, d.said, d.saidW, d.body = true, slices.Clone(lines), w, d.wrap(lines, w)
	}
	body := d.body
	d.top, d.rows, d.total = top, max(rows, 0), len(body)
	d.by(0)
	shown := body[min(d.scroll, len(body)):]
	shown = shown[:min(len(shown), d.rows)]
	if bw < w && d.rows > 0 {
		return strings.Join(d.side.Lay(d.gutter(env), shown, w, env.Theme), "\n")
	}
	return strings.Join(shown, "\n")
}

// Carries out a detail scroll action, reporting whether it was one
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

// Reports whether the cell lies on the scrollbar of the pane
func (d *detailPane) onBar(x, y, w int) bool {
	row := y - d.top
	return d.rows > 0 && row >= 0 && row < d.rows && w >= ScrollbarWidth && x >= w-2
}

// Reports whether a press at the cell takes hold of the scrollbar
func (d *detailPane) grabs(x, y, w int, env *Env) bool {
	return d.onBar(x, y, w) && d.gutter(env).OnTrack(y-d.top)
}

// Pages for a click on a cap, takes hold of the thumb for one on the track, reporting whether the click landed in the pane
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

// Follows a drag of the thumb to row y, reporting whether one is going
func (d *detailPane) drag(y int, env *Env) bool {
	if d.held <= 0 {
		return false
	}
	d.scroll = d.gutter(env).DragTo(y-d.top, d.held-1)
	return true
}

// Lets go of the thumb
func (d *detailPane) release() { d.held = 0 }

// Scrolls by n for a wheel at row y, reporting whether the wheel was over the pane
func (d *detailPane) wheel(y, n int) bool {
	if !d.covers(y) {
		return false
	}
	d.by(n)
	return true
}

// Reports whether row y of the list falls on the pane as last painted
func (d *detailPane) covers(y int) bool {
	return d.rows > 0 && y >= d.top && y < d.top+d.rows
}

// Filter row with a glyph, the query edited with the keys every field shares, a cursor while it takes typing and a count at the right
type searchBar struct {
	in     *field.Field
	active bool
	// Always takes typing once opened, as the bar of a list to pick from does
	pinned bool
	// Columns the query had in the last view, where its caret was placed
	room int
}

// Field of the bar, made on first use
func (b *searchBar) input() *field.Field {
	if b.in == nil {
		b.in = field.New("")
	}
	return b.in
}

// Takes typing, keeping any query it already holds
func (b *searchBar) Open() { b.active = true }

// Keeps the query and stops taking typing, a pinned bar going on taking it
func (b *searchBar) Accept() { b.active = b.active && b.pinned }

// Drops the query and stops taking typing, a pinned bar going on taking it
func (b *searchBar) Close() {
	b.active = b.active && b.pinned
	b.in = nil
}

// Reports whether the bar takes typing
func (b *searchBar) Active() bool { return b.active }

// Reports whether the bar shows, while it takes typing or holds a query
func (b *searchBar) Shown() bool { return b.active || b.Query() != "" }

// Shows the bar taking typing, or drops it with its query when it already shows
func (b *searchBar) Toggle() {
	if b.Shown() {
		b.Close()
		return
	}
	b.Open()
}

// Keymap contexts while the bar takes typing, the toggle key closing it again until the first character, the field keys last
func (b *searchBar) Contexts() []string {
	if b.Query() == "" && !b.pinned {
		return []string{keys.Search, keys.Filter, keys.Text}
	}
	return []string{keys.Search, keys.Text}
}

// Text searched for
func (b *searchBar) Query() string {
	if b.in == nil {
		return ""
	}
	return b.in.Value()
}

// Carries out an editing action on the query, reporting whether the query changed, with the command it needs
func (b *searchBar) Action(id string) (bool, tea.Cmd) {
	before := b.Query()
	cmd, _ := b.input().Action(id)
	return b.Query() != before, cmd
}

// Takes typed or pasted text into the query, reporting whether it changed
func (b *searchBar) Take(msg tea.Msg) bool { return b.input().Take(msg) }

// Column the terminal cursor sits at inside the bar
func (b *searchBar) CursorX() int {
	_, caret := b.input().Line(max(b.room, 1))
	return 3 + caret
}

// Row at width with the count at the right, lit as a field while it takes typing and its list has the keys
func (b *searchBar) View(w int, count string, placeholder string, keyed bool, t theme.Theme) string {
	glyph := t.Glyphs.Search
	base := lipgloss.NewStyle()
	lit := b.active && keyed
	if lit {
		base = base.Background(t.Ghost)
	}
	right := ""
	if count != "" {
		right = base.Foreground(t.TextDim).Render(count + " ")
	}
	b.room = max(w-3-ansi.StringWidth(right)-1, 1)
	query, _ := b.input().Line(b.room)
	text := base.Foreground(t.Text).Render(query)
	if b.Query() == "" {
		text = base.Foreground(t.TextDim).Render(placeholder)
	}
	mark := t.TextDim
	if lit || b.Query() != "" {
		mark = t.Accent
	}
	left := base.Foreground(mark).Render(" "+glyph+" ") + text
	lw, rw := ansi.StringWidth(left), ansi.StringWidth(right)
	if lw+rw+1 > w {
		return render.Fit(left, w, t)
	}
	return left + base.Render(strings.Repeat(" ", w-lw-rw)) + right
}

// Puts text into the query as if typed, line breaks folded into spaces
func (b *searchBar) Type(text string) { b.input().Insert(text) }
