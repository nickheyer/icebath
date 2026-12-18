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

// Scrollbar configures a vertical scrollbar rendered in the right rail.
type Scrollbar = render.Scrollbar

// ScrollHit identifies the action triggered by a scrollbar click.
type ScrollHit = render.ScrollHit

// ScrollPart identifies a scrollbar region for hover highlighting.
type ScrollPart = render.ScrollPart

// Grip tracks pointer hover and drag state for a scrollbar.
type Grip = render.Grip

const (
	ScrollNone     = render.ScrollNone
	ScrollPageUp   = render.ScrollPageUp
	ScrollPageDown = render.ScrollPageDown
	ScrollJump     = render.ScrollJump
)

// detailPane manages a scrollable detail block below a divider with its own scrollbar.
type detailPane struct {
	scroll int
	owner  int
	top    int
	rows   int
	total  int
	// grip tracks scrollbar hover and thumb drag state.
	grip render.Grip
	// said, saidW, and body cache wrapped detail lines for the current width.
	saidOK bool
	said   []string
	saidW  int
	body   []string
	// side caches rows composited with the scrollbar.
	side render.Scrolled
}

// by scrolls the detail pane by n lines within valid bounds.
func (d *detailPane) by(n int) {
	d.scroll = min(max(d.scroll+n, 0), max(d.total-d.rows, 0))
}

// hide collapses the detail pane and clears scrollbar pointer state.
func (d *detailPane) hide() {
	d.rows, d.total = 0, 0
	d.grip.Drop()
}

// overflows reports whether the detail content exceeds visible rows.
func (d *detailPane) overflows() bool { return d.total > d.rows }

// gutter builds the Scrollbar state with detail paging shortcuts and pointer state.
func (d *detailPane) gutter(env *Env) Scrollbar {
	return d.grip.On(Scrollbar{Height: d.rows, Total: d.total, Offset: d.scroll, Visible: d.rows, Up: env.Keys.First("detail.scroll.up"),
		Down: env.Keys.First("detail.scroll.down")})
}

// lit returns the hovered or dragged scrollbar part for view cache keys.
func (d *detailPane) lit(env *Env) ScrollPart { return d.gutter(env).Lit() }

// wrap wraps detail lines to the pane's text width, expanding tabs to spaces and preserving ANSI styles.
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

// view renders lines for owner starting at row top, adding a scrollbar when content overflows.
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

// act handles detail pane paging actions and reports whether the action was handled.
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

// onBar reports whether (x, y) is on the detail pane's scrollbar rail.
func (d *detailPane) onBar(x, y, w int) bool {
	row := y - d.top
	return d.rows > 0 && d.overflows() && row >= 0 && row < d.rows && x >= w-space.Rail
}

// grabs reports whether pressing (x, y) grabs the detail scrollbar thumb.
func (d *detailPane) grabs(x, y, w int, env *Env) bool {
	return d.onBar(x, y, w) && d.gutter(env).OnTrack(y-d.top)
}

// click handles clicks on the detail scrollbar caps or track, reporting whether (x, y) is inside the pane.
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

// drag updates the detail scroll offset during a thumb drag and reports whether a drag is active.
func (d *detailPane) drag(y int, pressed bool, env *Env) bool {
	top, held := d.grip.Drag(d.gutter(env), y-d.top, pressed)
	if held {
		d.scroll = top
	}
	return held
}

// release ends an active thumb drag and reports whether one was active.
func (d *detailPane) release() bool { return d.grip.Release() }

// hover updates scrollbar hover state at (x, y) and reports whether it changed.
func (d *detailPane) hover(x, y, w int, env *Env) bool {
	return d.grip.Hover(d.gutter(env), y-d.top, d.onBar(x, y, w))
}

// wheel scrolls the detail pane by n when y is over it.
func (d *detailPane) wheel(y, n int) bool {
	if !d.covers(y) {
		return false
	}
	d.by(n)
	return true
}

// covers reports whether row y falls within the detail pane.
// railed reports whether card row y is a row of the pane with its scrollbar rail beside it.
func (d *detailPane) railed(y int) bool { return d.covers(y) && d.overflows() }

func (d *detailPane) covers(y int) bool {
	return d.rows > 0 && y >= d.top && y < d.top+d.rows
}

// searchBar renders the inline filter input row with search glyph and match count.
type searchBar struct {
	in     *field.Field
	active bool
	// pinned bars stay active after opening, as in pick lists.
	pinned bool
	// room tracks the query input width from the last render.
	room int
}

// input lazily initializes and returns the filter field.
func (b *searchBar) input() *field.Field {
	if b.in == nil {
		b.in = field.New("")
	}
	return b.in
}

// Open activates the filter bar for typing.
func (b *searchBar) Open() { b.active = true }

// Accept commits the query and stops typing unless pinned.
func (b *searchBar) Accept() { b.active = b.active && b.pinned }

// Close clears the query and deactivates the filter bar unless pinned.
func (b *searchBar) Close() {
	b.active = b.active && b.pinned
	b.in = nil
}

// Active reports whether the filter bar is accepting input.
func (b *searchBar) Active() bool { return b.active }

// Shown reports whether the filter bar is active or has a query.
func (b *searchBar) Shown() bool { return b.active || b.Query() != "" }

// Toggle opens the filter bar, or closes and clears it if already open.
func (b *searchBar) Toggle() {
	if b.Shown() {
		b.Close()
		return
	}
	b.Open()
}

// Contexts returns active keymap contexts for the filter bar.
func (b *searchBar) Contexts() []string {
	if b.Query() == "" && !b.pinned {
		return []string{keys.Search, keys.Filter, keys.Text}
	}
	return []string{keys.Search, keys.Text}
}

// Query returns the current filter text.
func (b *searchBar) Query() string {
	if b.in == nil {
		return ""
	}
	return b.in.Value()
}

// Action applies an editing action to the query field.
func (b *searchBar) Action(id string) (bool, tea.Cmd) {
	before := b.Query()
	cmd, _ := b.input().Action(id)
	return b.Query() != before, cmd
}

// Take passes typed or pasted input to the query field.
func (b *searchBar) Take(msg tea.Msg) bool { return b.input().Take(msg) }

// CursorX returns the terminal cursor column within the filter bar.
func (b *searchBar) CursorX() int {
	_, caret := b.input().Line(max(b.room, 1))
	return space.Lead + caret
}

// View renders the filter bar row with search glyph, query, and right-aligned match count.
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

// Type inserts text into the filter query.
func (b *searchBar) Type(text string) { b.input().Insert(text) }
