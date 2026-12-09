package wm

import (
	"image/color"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/anim"
	"github.com/nickheyer/icebath/v2/pkg/ui/field"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
)

// highlightSpring moves the selection highlight between rows, quick enough to keep up with a held key.
var highlightSpring = anim.Spring{Frequency: 26, Damping: 1}

// One row the palette offers
type Item struct {
	ID     string
	Title  string
	Detail string
	Keys   string
	// Group is the heading for the row while nothing is typed, and rows with the same heading come together. Typed text finds the row by
	// its heading too. No headings show when no row has a Group
	Group string
	// Again marks a second listing for a row, such as under the heading for recently used rows. The palette drops it once text is typed,
	// so the found count never includes it
	Again bool
	Run   func() tea.Cmd
}

// HiddenText returns the words for the rows that a scrolled picker or table hides above and below, in the window language.
func HiddenText(above, below int) string {
	var parts []string
	if above > 0 {
		parts = append(parts, lang.T("↑ %d more", above))
	}
	if below > 0 {
		parts = append(parts, lang.T("↓ %d more", below))
	}
	return strings.Join(parts, " · ")
}

type scored struct {
	item  Item
	score int
	hits  []int
}

// line is one line on the sheet: a match's line, a group heading's line, or the gap above a heading.
type line struct {
	// match is the match that the line shows, or -1 on a heading or a gap
	match int
	// Line among the match's lines, zero on its first line and on a heading or a gap. A match takes more lines only where its title is wider
	// than the row and wraps
	part int
	// head is the heading text that the line shows, in capitals. It is empty on a match or a gap
	head string
}

// itemKey keeps the lowered row texts for matching typed text, made once when the rows are put in: the title as letters and as text, the
// title led by the heading, with lead counting the letters that the heading and the space after it take, and the detail.
type itemKey struct {
	title, led []rune
	lowered    string
	lead       int
	detail     string
}

// Palette is a fuzzy command picker. The user types into the bar field, and the matches hang below it.
type Palette struct {
	theme theme.Theme
	items []Item
	// keys has the match texts for each row, in row order
	keys []itemKey
	// Text typed into the field, edited with the keys every field shares
	input   *field.Field
	matches []scored
	sel     int
	// lines has the sheet's lines, the matches with the headings and gaps between their groups, at has each match's first line, and
	// arrangedW is the row width of the lines' layout, which is the wrapping width for titles and headings
	lines     []line
	at        []int
	arrangedW int
	// asked is the query behind the last matches. A different query puts the selection back on the first match
	asked string
	// First line shown, kept so the list scrolls only when the selection leaves it or the wheel turns
	top  int
	w    int
	rows int
	// hl is the highlight row, which glides after the selection
	hl    anim.Value
	glide bool
	// made counts how many times the matches were made, and drawn rows are cached by that count
	made uint64
	// Match lines before each line of the sheet, so the rows scrolled out of view are counted without walking every line
	before []int
	// Widths and wrapped details measured from the rows, which are put in once
	measured struct {
		ok           bool
		names, wants int
		// under caches, by row width, the line count for the longest wrapped detail. The palette lays rows out at the sheet width that the
		// bar sets and at the row width beside a scrollbar, two columns narrower
		under map[int]int
	}
	// Match rows as last drawn, by the place of the match among the matches
	drawn []paletteRow
	// Count of the themes put on the palette
	look uint64
	// barred reports whether the matches scrolled beside a scrollbar at the last view, bar has its cells as last drawn, and grip is its
	// pointer state
	barred   bool
	bar      paletteBar
	grip     render.Grip
	turns    *wheel.Wheel
	revealOn bool
}

// paletteBar caches the scrollbar cells beside the matches, with the scrollbar state and the look that produced them.
type paletteBar struct {
	at   render.Scrollbar
	look uint64
	col  []string
}

// paletteRow is a match row's lines as last drawn, with the state they show.
type paletteRow struct {
	made            uint64
	look            uint64
	selected, terse bool
	w, names        int
	lines           []string
}

// Puts the theme on the palette, every row drawn again
func (p *Palette) setTheme(t theme.Theme) {
	p.theme = t
	p.look++
}

// Builds a palette over the items
func NewPalette(t theme.Theme, items []Item) *Palette {
	p := &Palette{theme: t, items: items, input: field.New(""), hl: anim.NewValueWith(0, highlightSpring), revealOn: true}
	p.index()
	p.filter()
	return p
}

// index lowers the match texts for every row once, when the rows are put in, so each typed key scores the rows without building their
// text again.
func (p *Palette) index() {
	p.keys = slices.Grow(p.keys[:0], len(p.items))[:len(p.items)]
	for i, it := range p.items {
		lowered := strings.ToLower(it.Title)
		k := itemKey{title: []rune(lowered), lowered: lowered, detail: strings.ToLower(it.Detail)}
		if it.Group != "" {
			k.led = []rune(strings.ToLower(it.Group + " " + it.Title))
			k.lead = utf8.RuneCountInString(it.Group) + 1
		}
		p.keys[i] = k
	}
}

// Glides the highlight toward the selected row, jumping there when motion is off. It is drawn on whole rows, so it rests once it shows the
// row it glides to
func (p *Palette) Animate(dt float64) bool {
	p.hl.Set(float64(p.lineOf(p.sel) - p.top))
	if dt <= 0 {
		changed := p.glide || p.hl.Pos != p.hl.Target
		p.hl.Snap()
		p.glide = false
		return changed
	}
	p.glide = true
	return p.hl.StepCells(dt)
}

// highlightRow returns the row where the highlight is painted.
func (p *Palette) highlightRow() int {
	if !p.glide {
		return p.lineOf(p.sel) - p.top
	}
	return int(math.Round(p.hl.Pos))
}

// lineOf returns the first sheet line for the match, or 0 when no such match exists.
func (p *Palette) lineOf(match int) int {
	if match < 0 || match >= len(p.at) {
		return 0
	}
	return p.at[match]
}

// matchAt returns the match on the line, and false when the line is a heading, a gap or past the last line.
func (p *Palette) matchAt(at int) (int, bool) {
	if at < 0 || at >= len(p.lines) || p.lines[at].match < 0 {
		return 0, false
	}
	return p.lines[at].match, true
}

func (p *Palette) Title() string { return "" }
func (p *Palette) Glyph() string { return p.theme.Glyphs.Palette }
func (p *Palette) Key() string   { return "palette" }
func (p *Palette) Init() tea.Cmd { return nil }

// Keymap contexts in force, the picker keys ahead of the field keys
func (p *Palette) Contexts() []string {
	return []string{keys.Palette, keys.Text}
}

// Text typed so far
func (p *Palette) Query() string { return p.input.Value() }

// Measures the rows once: the widest name that carries a detail and the widest row
func (p *Palette) measure() {
	if p.measured.ok {
		return
	}
	names := 0
	for _, it := range p.items {
		if it.Detail != "" {
			names = max(names, ansi.StringWidth(it.Title))
		}
	}
	names = min(names, paletteNames)
	want := 0
	for _, it := range p.items {
		want = max(want, rowWidth(it, names))
	}
	p.measured.ok, p.measured.names, p.measured.wants, p.measured.under = true, names, want, nil
}

// Row under the selection, false when the typed text matches none
func (p *Palette) Lit() (Item, bool) {
	if p.sel < 0 || p.sel >= len(p.matches) {
		return Item{}, false
	}
	return p.matches[p.sel].item, true
}

// Count of the rows scrolled out of the sheet above and below, empty while every match shows
func (p *Palette) Status() string {
	if len(p.items) == 0 || len(p.before) != len(p.lines)+1 {
		return ""
	}
	n := len(p.lines)
	above := p.before[min(max(p.top, 0), n)]
	below := p.before[n] - p.before[min(max(p.top+p.limit(), 0), n)]
	if above == 0 && below == 0 {
		return ""
	}
	return HiddenText(above, below)
}

// Rows returns the row count that the sheet under the field wants: the match lines, plus the lines for the lit row detail when the rows
// leave their details out. It returns 0 when the palette has no rows.
func (p *Palette) Rows() int {
	if len(p.items) == 0 {
		return 0
	}
	return max(len(p.lines), 1) + p.under()
}

// Measure tells the palette its sheet's columns before its rows are counted. The rows take the sheet less the scrollbar's rail, which
// stays reserved whether or not the bar shows, so no row moves when the bar comes and goes. A title or a heading wider than the rows wraps,
// so the lines are laid out again for another width.
func (p *Palette) Measure(w int) {
	p.w = rowsOf(w)
	if p.w != p.arrangedW {
		p.arrange()
	}
}

// rowsOf returns the width of the palette's rows on a sheet w columns wide: the sheet less the scrollbar's rail.
func rowsOf(w int) int { return max(w-space.Rail, 1) }

// names returns the name column width: the widest title among rows with a detail, capped at paletteNames. The details start after that
// column.
func (p *Palette) names() int {
	p.measure()
	return p.measured.names
}

// rowWidth returns the columns a row takes to show its mark column, its title, its detail past the name column and its keys whole, its
// columns render.ColumnGap apart as a table's are, and the blank that ends the row.
func rowWidth(it Item, names int) int {
	w := ansi.StringWidth(it.Title)
	if it.Detail != "" {
		w = max(w, names) + render.ColumnGap + ansi.StringWidth(it.Detail)
	}
	if it.Keys != "" {
		w += render.ColumnGap + ansi.StringWidth(it.Keys)
	}
	return space.Lead + w + 1
}

// Columns the rows want so that every one of them shows whole, whatever is typed
func (p *Palette) Wants() int {
	p.measure()
	return p.measured.wants
}

// terse reports whether the rows leave their details out because one row cannot show its detail in full. A detail shows in full or not
// at all, and the palette then shows the lit row detail under the rows.
func (p *Palette) terse() bool {
	return p.w > 0 && p.Wants() > p.w
}

// under returns the line count under the rows for the lit row detail when the rows leave their details out. It is the line count for the
// longest wrapped detail, so the sheet keeps its height while the selection moves.
func (p *Palette) under() int {
	if !p.terse() {
		return 0
	}
	if lines, ok := p.measured.under[p.w]; ok {
		return lines
	}
	lines := 0
	for _, it := range p.items {
		if it.Detail != "" {
			lines = max(lines, len(strings.Split(render.Wrap(it.Detail, max(p.w-space.Lead, 1)), "\n")))
		}
	}
	// The cache drops every width at once when it reaches eight widths, so a sheet resized many times does not grow it
	if p.measured.under == nil || len(p.measured.under) >= 8 {
		p.measured.under = map[int]int{}
	}
	p.measured.under[p.w] = lines
	return lines
}

// How many rows the typed text found, nothing while none is typed
func (p *Palette) Tally() string {
	if strings.TrimSpace(p.Query()) == "" {
		return ""
	}
	return lang.N(len(p.matches), "%s found", "%s found", lang.Window().Number(len(p.matches)))
}

// Input returns the query in w columns, scrolled to keep the caret visible, and the caret's column.
func (p *Palette) Input(w int, bg color.Color) (string, int) {
	t := p.theme
	base := lipgloss.NewStyle().Background(bg)
	if w <= 0 || p.input.Empty() {
		return "", 0
	}
	text, caret := p.input.Line(w)
	if p.input.Whole() {
		return base.Foreground(t.Bg).Background(t.Ice).Render(text), caret
	}
	return base.Foreground(t.Text).Render(text), caret
}

// terms splits the query into lowered words as rune slices. The palette makes them once and scores every row with them.
func terms(query string) [][]rune {
	var out [][]rune
	for _, term := range strings.Fields(strings.ToLower(query)) {
		out = append(out, []rune(term))
	}
	return out
}

// fuzzyIn scores the query words against the letters in a lowered text and returns the matched positions, or false when the text does not
// contain every word. Each word must run through the text letter by letter, and a letter that does not follow the previous letter must
// start a word, so "wfl" finds "Windows Focus left" and a few letters scattered through a sentence find nothing.
func fuzzyIn(words [][]rune, t []rune) (int, []int, bool) {
	score := 0
	var hits []int
	for _, term := range words {
		s, at := match(term, t)
		if at == nil {
			return 0, nil, false
		}
		score += s
		hits = append(hits, at...)
	}
	slices.Sort(hits)
	return score, slices.Compact(hits), true
}

// match returns the best run for one query word through the text, or nil when the text has no run for the word.
func match(q, t []rune) (int, []int) {
	starts := func(i int) bool { return i == 0 || strings.ContainsRune(" :-./", t[i-1]) }
	best, found := 0, []int(nil)
	hits := make([]int, len(q))
	var walk func(k, from, score int)
	walk = func(k, from, score int) {
		if k == len(q) {
			if total := score - hits[0]; found == nil || total > best {
				best, found = total, slices.Clone(hits)
			}
			return
		}
		for i := from; i < len(t); i++ {
			next := k > 0 && i == hits[k-1]+1
			if t[i] != q[k] || k > 0 && !next && !starts(i) {
				continue
			}
			gain := 10
			if next {
				gain += 6
			}
			if starts(i) {
				gain += 4
			}
			hits[k] = i
			walk(k+1, i+1, score+gain)
		}
	}
	walk(0, 0, 0)
	return best, found
}

// filter matches the typed text against the lowered row texts from index, and lowers the query once for all the rows.
func (p *Palette) filter() {
	p.made++
	p.matches = p.matches[:0]
	query := p.Query()
	q := strings.ToLower(strings.TrimSpace(query))
	words := terms(query)
	typed := q != ""
	for i, it := range p.items {
		if typed && it.Again {
			continue
		}
		k := &p.keys[i]
		s, hits, ok := fuzzyIn(words, k.title)
		// The heading words find the row too, and that row ranks under every row that matched by title
		if !ok && it.Group != "" {
			if led, at, found := fuzzyIn(words, k.led); found {
				s, ok = led-500, true
				for _, h := range at {
					if h >= k.lead {
						hits = append(hits, h-k.lead)
					}
				}
			}
		}
		// A title that is the query, or starts with it, leads every looser match
		switch {
		case q == "":
		case k.lowered == q:
			s += 2000
		case strings.HasPrefix(k.lowered, q):
			s += 1000
		}
		// A detail matches only where it holds the query as typed, and ranks under every title
		if !ok {
			at := strings.Index(k.detail, q)
			if at < 0 {
				continue
			}
			s, hits = -1000-at, nil
		}
		p.matches = append(p.matches, scored{item: it, score: s, hits: hits})
	}
	if p.Query() != "" {
		sort.SliceStable(p.matches, func(i, j int) bool { return p.matches[i].score > p.matches[j].score })
	}
	// A changed query moves the selection to the best match at the top, wherever it was before
	if p.Query() != p.asked {
		p.asked, p.sel, p.top = p.Query(), 0, 0
	}
	if p.sel >= len(p.matches) {
		p.sel = max(0, len(p.matches)-1)
	}
	p.arrange()
	p.revealOn = true
	p.reveal()
}

// arrange lays the matches out as lines at the row width, with a heading over every group and space.Gap blank lines between groups while
// nothing is typed and a row has a heading. A match takes one line, and more where its title is wider than the row's text and wraps, and
// a heading wider than the row wraps too, so every title and heading shows whole. Before the width is known, nothing wraps.
func (p *Palette) arrange() {
	p.arrangedW = p.w
	p.lines = p.lines[:0]
	p.at = slices.Grow(p.at[:0], len(p.matches))[:len(p.matches)]
	room := p.textRoom(p.w)
	grouped := strings.TrimSpace(p.Query()) == "" && slices.ContainsFunc(p.matches, func(m scored) bool { return m.item.Group != "" })
	for i, m := range p.matches {
		if grouped && (i == 0 || m.item.Group != p.matches[i-1].item.Group) {
			for range space.Gap * min(i, 1) {
				p.lines = append(p.lines, line{match: -1})
			}
			head := []string{lang.Upper(m.item.Group)}
			if p.w > 0 {
				head = strings.Split(render.Wrap(head[0], max(p.w-space.Lead, 1)), "\n")
			}
			for _, part := range head {
				p.lines = append(p.lines, line{match: -1, head: part})
			}
		}
		p.at[i] = len(p.lines)
		parts := 1
		if p.w > 0 && ansi.StringWidth(m.item.Title) > room {
			parts = len(strings.Split(render.Wrap(m.item.Title, room), "\n"))
		}
		for part := range parts {
			p.lines = append(p.lines, line{match: i, part: part})
		}
	}
	p.before = slices.Grow(p.before[:0], len(p.lines)+1)
	count := 0
	for _, l := range p.lines {
		p.before = append(p.before, count)
		if l.match >= 0 && l.part == 0 {
			count++
		}
	}
	p.before = append(p.before, count)
}

// textRoom returns the columns that a row's text takes in a row w columns wide: the row less its mark column and blank, and the blank that
// ends the row.
func (p *Palette) textRoom(w int) int { return max(w-1-space.Lead, 1) }

// partsOf returns the number of lines that match i takes.
func (p *Palette) partsOf(i int) int {
	n := 0
	for at := p.lineOf(i); at < len(p.lines) && p.lines[at].match == i; at++ {
		n++
	}
	return max(n, 1)
}

func (p *Palette) Update(msg tea.Msg) (Card, tea.Cmd) {
	switch msg := msg.(type) {
	case ActionMsg:
		return p, p.action(msg.ID)
	case tea.KeyPressMsg, tea.PasteMsg, tea.ClipboardMsg:
		if p.input.Take(msg) {
			p.filter()
		}
		return p, nil
	case tea.MouseClickMsg:
		switch {
		case msg.Button != tea.MouseLeft:
		case p.onBar(msg.X, msg.Y):
			p.pressBar(msg.Y)
		case msg.X >= 0 && msg.X < p.w && p.onRow(msg.Y):
			p.sel, _ = p.matchAt(p.top + msg.Y)
			return p, p.pick()
		}
	case tea.MouseMotionMsg:
		if top, held := p.grip.Drag(p.scrollbar(), msg.Y, msg.Button == tea.MouseLeft); held {
			p.scroll(top - p.top)
			return p, nil
		}
		if msg.Button == tea.MouseNone && msg.X >= 0 && msg.X < p.w && p.onRow(msg.Y) {
			p.sel, _ = p.matchAt(p.top + msg.Y)
		}
	case tea.MouseReleaseMsg:
		p.grip.Release()
		p.grip.Hover(p.scrollbar(), msg.Y, p.onBar(msg.X, msg.Y))
	case tea.MouseWheelMsg:
		if step := wheelStep(&p.turns, msg, time.Now()); step != 0 {
			p.scroll(step)
		}
	}
	return p, nil
}

// Carries out a keymap action on the query or the selection
func (p *Palette) action(id string) tea.Cmd {
	switch id {
	case "palette.pick":
		return p.pick()
	case "palette.down":
		p.move(1)
	case "palette.up":
		p.move(-1)
	case "palette.page.down":
		p.move(8)
	case "palette.page.up":
		p.move(-8)
	default:
		before := p.Query()
		cmd, _ := p.input.Action(id)
		if p.Query() != before {
			p.filter()
		}
		return cmd
	}
	return nil
}

func (p *Palette) move(d int) {
	if len(p.matches) == 0 {
		return
	}
	p.sel = min(max(p.sel+d, 0), len(p.matches)-1)
	p.revealOn = true
	p.reveal()
}

// Reports whether content row y shows a match
func (p *Palette) onRow(y int) bool {
	_, ok := p.matchAt(p.top + y)
	return y >= 0 && y < p.limit() && ok
}

// Scrolls the list viewport by d rows without jumping selection on wheel ticks.
func (p *Palette) scroll(d int) {
	if len(p.matches) == 0 {
		return
	}
	limit := p.limit()
	p.top = min(max(p.top+d, 0), max(len(p.lines)-limit, 0))
	p.revealOn = false
}

// reveal scrolls the matches just enough to show every line of the selection within the matches' lines, or its first lines when it is
// taller than the rows. The heading over a group's first row comes into sight with that row.
func (p *Palette) reveal() {
	limit := p.limit()
	at := p.lineOf(p.sel)
	end := at + p.partsOf(p.sel) - 1
	first := at
	if at > 0 && at <= len(p.lines) && p.lines[at-1].head != "" && end-(at-1) < limit {
		first = at - 1
	}
	if end >= p.top+limit {
		p.top = end - limit + 1
	}
	if first < p.top {
		p.top = first
	}
	p.top = min(max(p.top, 0), max(len(p.lines)-limit, 0))
}

// Runs the selected item, dismissing itself unless the item showed another overlay. With no row it only goes
func (p *Palette) pick() tea.Cmd {
	if len(p.items) == 0 {
		return RequestDismissOf(p)
	}
	if p.sel >= len(p.matches) {
		return nil
	}
	it := p.matches[p.sel].item
	if it.Run == nil {
		return RequestDismissOf(p)
	}
	return tea.Batch(RequestDismissOf(p), it.Run())
}

func (p *Palette) limit() int { return max(p.rows, 1) }

// fit lays the sheet out for rows rw columns wide. It sets whether the rows leave their details out, the line count under them for the
// lit row detail, the row count for the matches and the first visible line.
func (p *Palette) fit(rw, h int, listing bool) (terse bool, under int) {
	p.w = rw
	if rw != p.arrangedW {
		p.arrange()
	}
	terse = p.terse()
	if listing {
		under = p.under()
	}
	p.rows = h - under
	if p.revealOn {
		p.revealOn = false
		p.reveal()
	} else {
		limit := p.limit()
		p.top = min(max(p.top, 0), max(len(p.lines)-limit, 0))
	}
	return terse, under
}

// scrollbar returns the scrollbar beside the visible matches, lit where the pointer is on it.
func (p *Palette) scrollbar() render.Scrollbar {
	return p.grip.On(render.Scrollbar{Height: p.limit(), Total: len(p.lines), Offset: p.top, Visible: p.limit()})
}

// onBar reports whether a content cell lies on the scrollbar's rail beside the matches while they scroll.
func (p *Palette) onBar(x, y int) bool { return p.barred && x >= p.w && y >= 0 && y < p.limit() }

// Grabs reports whether a press at the content cell grabs the scrollbar's thumb, which the drag then moves.
func (p *Palette) Grabs(x, y int) bool { return p.onBar(x, y) && p.scrollbar().OnTrack(y) }

// Hover lights the part of the scrollbar under the pointer, and reports whether the lit part changed.
func (p *Palette) Hover(x, y int) bool { return p.grip.Hover(p.scrollbar(), y, p.onBar(x, y)) }

// barCells returns the scrollbar's cells beside the matches, drawn again only after the matches' place, their line count, the part lit
// under the pointer or the look changed.
func (p *Palette) barCells() []string {
	bar := p.scrollbar()
	if d := &p.bar; d.col == nil || d.look != p.look || !d.at.Same(bar) {
		*d = paletteBar{at: bar, look: p.look, col: bar.Column(p.theme)}
	}
	return p.bar.col
}

// pressBar pages the matches for a click on a scrollbar cap, and grabs the thumb for a click on its track. The highlight stays on a visible
// match.
func (p *Palette) pressBar(y int) {
	switch hit, top := p.grip.Press(p.scrollbar(), y); hit {
	case render.ScrollPageUp:
		p.scroll(-max(p.limit()-1, 1))
	case render.ScrollPageDown:
		p.scroll(max(p.limit()-1, 1))
	case render.ScrollJump:
		p.scroll(top - p.top)
	}
}

// View returns the sheet's match rows, and the field paints the input itself. The rows leave the sheet's last two columns to the
// scrollbar's rail whether or not the bar shows, and matches that run past the rows scroll beside the bar there.
func (p *Palette) View(w, h int) string {
	listing := len(p.items) > 0
	terse, under := p.fit(rowsOf(w), h, listing)
	p.barred = listing && len(p.matches) > 0 && len(p.lines) > p.limit()
	if !p.barred {
		p.grip.Drop()
	}
	rw := p.w
	t := p.theme
	var lines []string
	switch {
	case !listing:
		// No row to show, the sheet left empty
	case len(p.matches) == 0:
		dim := lipgloss.NewStyle().Background(t.Surface).Foreground(t.TextDim)
		lines = append(lines, dim.Render(strings.Repeat(" ", space.Lead)+lang.T("Nothing matches.")))
	default:
		// The highlight lights every line of the match it is on
		lit, ok := p.matchAt(p.top + p.highlightRow())
		if !ok {
			lit = -1
		}
		// The details start in one column, past the longest name of every row, so the column stays where it is as the rows scroll
		names := p.names()
		plain := lipgloss.NewStyle().Background(t.Surface)
		for at := p.top; at < len(p.lines) && at < p.top+p.limit(); at++ {
			switch l := p.lines[at]; {
			case l.match >= 0:
				rows := p.rowAt(l.match, l.match == lit, rw, names, terse)
				lines = append(lines, rows[min(l.part, len(rows)-1)])
			case l.head != "":
				lines = append(lines, plain.Render(strings.Repeat(" ", space.Lead))+plain.Foreground(t.TextDim).Bold(true).Render(l.head)+
					plain.Render(strings.Repeat(" ", max(rw-space.Lead-ansi.StringWidth(l.head), 0))))
			default:
				lines = append(lines, plain.Render(strings.Repeat(" ", max(rw, 0))))
			}
		}
		if p.barred {
			for i, cell := range p.barCells() {
				if i < len(lines) {
					lines[i] += " " + cell
				}
			}
		}
	}
	// The detail the rows left out, of the lit row, on lines that are there whether or not it has one
	if under > 0 {
		var said []string
		if it, ok := p.Lit(); ok && it.Detail != "" {
			said = strings.Split(render.Wrap(it.Detail, max(rw-space.Lead, 1)), "\n")
		}
		dim := lipgloss.NewStyle().Background(t.Surface).Foreground(t.TextDim)
		for i := range under {
			text := ""
			if i < len(said) {
				text = said[i]
			}
			lines = append(lines, dim.Render(strings.Repeat(" ", space.Lead)+text+strings.Repeat(" ", max(w-space.Lead-ansi.StringWidth(text), 0))))
		}
	}
	return strings.Join(lines, "\n")
}

// Widest the column of names grows before a longer name pushes its own detail right
const paletteNames = 24

// Lines of match i's row, drawn again only when the matches were made again, the theme changed or the row is lit, terse or measured
// otherwise, so a highlight gliding over the rows draws only the rows it leaves and reaches
func (p *Palette) rowAt(i int, selected bool, w, names int, terse bool) []string {
	if len(p.drawn) != len(p.matches) {
		p.drawn = slices.Grow(p.drawn[:0], len(p.matches))[:len(p.matches)]
	}
	d := &p.drawn[i]
	if d.made == p.made && d.look == p.look && d.selected == selected && d.terse == terse && d.w == w && d.names == names && d.lines != nil {
		return d.lines
	}
	*d = paletteRow{made: p.made, look: p.look, selected: selected, terse: terse, w: w, names: names, lines: p.row(p.matches[i], selected, w, names, terse)}
	return d.lines
}

// row returns a match row's lines w wide: the mark column with the notch on the first line while selected, the title at the lead column
// with its hits lit, the detail dimmed in a column render.ColumnGap past names cells of name unless the rows leave theirs out, and the keys
// at least render.ColumnGap columns after the rest, ending one blank before the row's end, so the text keeps off the edge of the lit row.
// Every part shows whole: a title wider than the row's text wraps over more lines, and keys that do not fit beside the whole title on its
// line are left out. Details show only while every row fits whole with its detail (Palette.terse).
func (p *Palette) row(m scored, selected bool, w, names int, terse bool) []string {
	t := p.theme
	bg := t.Surface
	if selected {
		bg = t.Steel
		if !t.Plain {
			bg = theme.Mix(t.Surface, t.Ice, 0.1)
		}
	}
	fg, hit, dim, key := t.On(bg), t.Over(bg, t.Ice), t.Over(bg, t.TextDim), t.Over(bg, t.Ice)
	base := lipgloss.NewStyle().Background(bg)
	blank := base.Render(strings.Repeat(" ", space.Lead))
	lead := blank
	if selected {
		lead = base.Foreground(t.Over(bg, t.Accent)).Render(t.Glyphs.Notch) + base.Render(strings.Repeat(" ", space.Lead-space.Mark))
	}
	// Letters the query hit lit, each run of lit or plain letters on one line styled as one
	var sb strings.Builder
	runes := []rune(m.item.Title)
	hits := map[int]bool{}
	for _, h := range m.hits {
		hits[h] = true
	}
	lit, plain := base.Foreground(hit).Bold(true), base.Foreground(fg)
	for from := 0; from < len(runes); {
		to := from + 1
		for runes[from] != '\n' && to < len(runes) && runes[to] != '\n' && hits[to] == hits[from] {
			to++
		}
		if hits[from] {
			sb.WriteString(lit.Render(string(runes[from:to])))
		} else {
			sb.WriteString(plain.Render(string(runes[from:to])))
		}
		from = to
	}
	title := sb.String()
	room := p.textRoom(w)
	tw := ansi.StringWidth(m.item.Title)
	right, rw := "", 0
	if kw := ansi.StringWidth(m.item.Keys); m.item.Keys != "" && tw+render.ColumnGap+kw <= room {
		right, rw = base.Foreground(key).Render(m.item.Keys), kw
	}
	detail := ""
	if m.item.Detail != "" && !terse {
		gap := max(names-tw, 0) + render.ColumnGap
		detail = base.Render(strings.Repeat(" ", gap)) + base.Foreground(dim).Render(m.item.Detail)
	}
	parts := []string{title + detail}
	if tw > room {
		parts = strings.Split(render.Wrap(title, room), "\n")
	}
	out := make([]string, len(parts))
	for k, part := range parts {
		start, end, ew := lead, "", 0
		if k > 0 {
			start = blank
		}
		if k == 0 {
			end, ew = right, rw
		}
		pad := max(w-1-space.Lead-ansi.StringWidth(part)-ew, 0)
		out[k] = start + part + base.Render(strings.Repeat(" ", pad)) + end + base.Render(" ")
	}
	return out
}

// Command is an action that the palette lists and the keymap fires. The manager defines some commands, and the app registers others.
type Command struct {
	ID    string
	Title string
	// Text returns the title when the palette shows it, for a title that follows the application language
	Text func() string
	// Detail says in a few words what the command does, shown beside the title. When it is empty, the palette shows the description for
	// the key action with the same ID
	Detail string
	// Group is the palette heading for the command. Commands with the same heading stay together in their listed order
	Group string
	// Reports whether the command applies right now, always when nil
	When func() bool
	// Listed under every other command, where the way out of the application belongs
	Last bool
	Run  func() tea.Cmd
}

// Reports whether the command applies right now
func (c Command) Ready() bool { return c.When == nil || c.When() }

// TitleText returns the command title in the application language. It calls Text when Text is set, and otherwise looks up the title copy
// for the command in the language catalog, with Title as the fallback.
func (c Command) TitleText() string {
	if c.Text != nil {
		return c.Text()
	}
	return lang.Copy("command", c.ID, "title", c.Title)
}

// The palette lists the manager's commands under these headings, and the recently used commands under GroupRecent. The focused window's
// actions are listed under the window's kind, such as Session.
const (
	GroupRecent        = "Recent"
	GroupWindows       = "Windows"
	GroupTabs          = "Tabs"
	GroupLayout        = "Layout"
	GroupSpaces        = "Spaces"
	GroupNotifications = "Notifications"
)

// recentShown is the maximum number of recently used commands that the palette lists first.
const recentShown = 5

// builtin returns the commands that the manager answers itself. App commands take precedence over them. Each command reads the manager
// state when it is checked or run, so builtin makes the list only once.
func (m *Model) builtin() []Command {
	if m.builtins == nil {
		m.builtins = m.ownCommands()
	}
	return m.builtins
}

// ownCommands returns the manager's own commands, which builtin makes once.
func (m *Model) ownCommands() []Command {
	hasTiles := func() bool { return m.Active() != nil && len(m.Active().tiles) > 1 }
	hasMultiple := func() bool { ws := m.Active(); return ws != nil && len(ws.tiles)+len(ws.floats) > 1 }
	hasFocus := func() bool { return m.focused() != nil }
	hasGroup := func() bool {
		e := m.focused()
		if e == nil {
			return false
		}
		g, grouped := e.card.(*Tabs)
		return grouped && g.Len() > 1
	}
	out := []Command{
		{ID: "palette", Run: m.OpenPalette},
		{ID: "workspace.next", Group: GroupSpaces, Title: "Next space", When: func() bool { return len(m.spaces) > 1 }, Run: func() tea.Cmd { return m.Switch((m.active + 1) % len(m.spaces)) }},
		{ID: "workspace.prev", Group: GroupSpaces, Title: "Previous space", When: func() bool { return len(m.spaces) > 1 }, Run: func() tea.Cmd { return m.Switch((m.active - 1 + len(m.spaces)) % len(m.spaces)) }},
		{ID: "window.focus.left", Group: GroupWindows, Title: "Focus left", When: hasMultiple, Run: func() tea.Cmd { return m.FocusDir(Left) }},
		{ID: "window.focus.right", Group: GroupWindows, Title: "Focus right", When: hasMultiple, Run: func() tea.Cmd { return m.FocusDir(Right) }},
		{ID: "window.focus.up", Group: GroupWindows, Title: "Focus up", When: hasMultiple, Run: func() tea.Cmd { return m.FocusDir(Up) }},
		{ID: "window.focus.down", Group: GroupWindows, Title: "Focus down", When: hasMultiple, Run: func() tea.Cmd { return m.FocusDir(Down) }},
		{ID: "window.cycle", Group: GroupWindows, Title: "Focus next", When: hasMultiple, Run: func() tea.Cmd { return m.Cycle(1) }},
		{ID: "window.cycle.back", Group: GroupWindows, Title: "Focus previous", When: hasMultiple, Run: func() tea.Cmd { return m.Cycle(-1) }},
		{ID: "window.move.left", Group: GroupWindows, Title: "Move left", When: hasMultiple, Run: func() tea.Cmd { return m.Move(Left) }},
		{ID: "window.move.right", Group: GroupWindows, Title: "Move right", When: hasMultiple, Run: func() tea.Cmd { return m.Move(Right) }},
		{ID: "window.move.up", Group: GroupWindows, Title: "Move up", When: hasMultiple, Run: func() tea.Cmd { return m.Move(Up) }},
		{ID: "window.move.down", Group: GroupWindows, Title: "Move down", When: hasMultiple, Run: func() tea.Cmd { return m.Move(Down) }},
		{ID: "window.master", Group: GroupWindows, Title: "Make main", When: hasTiles, Run: m.SwapMaster},
		{ID: "window.zoom", Group: GroupWindows, Title: "Fullscreen", When: hasFocus, Run: m.ToggleZoom},
		{ID: "window.float", Group: GroupWindows, Title: "Float", When: hasFocus, Run: m.ToggleFloat},
		{ID: "window.close", Group: GroupWindows, Title: "Close", When: func() bool { e := m.focused(); return e != nil && closable(e.card) }, Run: m.CloseFocused},
		{ID: "window.attention", Group: GroupWindows, Title: "Waiting window", When: m.needsYou, Run: m.FocusAttention},
		{ID: "tabs.join", Group: GroupTabs, Title: "Merge into tab", When: func() bool {
			e := m.focused()
			return e != nil && !e.floating && besideTile(m.Active(), e) != nil
		}, Run: m.JoinTab},
		{ID: "tabs.split", Group: GroupTabs, Title: "Split tab out", When: hasGroup, Run: m.SplitTab},
		{ID: "tabs.cycle", Group: GroupTabs, Title: "Next tab", When: hasGroup, Run: func() tea.Cmd { return m.CycleTab(1) }},
		{ID: "tabs.cycle.back", Group: GroupTabs, Title: "Previous tab", When: hasGroup, Run: func() tea.Cmd { return m.CycleTab(-1) }},
		{ID: "panel.close", When: func() bool {
			e := m.focused()
			return e != nil && closable(e.card) && slices.Contains(contextsOf(e.card), keys.Panel)
		}, Run: m.CloseFocused},
		{ID: "window.grow", Group: GroupWindows, Title: "Grow", When: hasTiles, Run: func() tea.Cmd { return m.Resize(0.05) }},
		{ID: "window.shrink", Group: GroupWindows, Title: "Shrink", When: hasTiles, Run: func() tea.Cmd { return m.Resize(-0.05) }},
		{ID: "layout.reset", Group: GroupLayout, Title: "Reset sizes", When: hasTiles, Run: m.ResetLayout},
		{ID: "layout.toggle", Group: GroupLayout, Title: "Switch layout", When: hasTiles, Run: m.ToggleLayout},
		{ID: "layout.dwindle", Group: GroupLayout, Title: "Spiral", When: func() bool { return hasTiles() && m.Active().mode != Dwindle }, Run: func() tea.Cmd { return m.SetLayout(Dwindle) }},
		{ID: "layout.main.more", Group: GroupLayout, Title: "More main windows", When: func() bool { return hasTiles() && m.Active().mode == Master }, Run: func() tea.Cmd { return m.SetMainCount(1) }},
		{ID: "layout.main.fewer", Group: GroupLayout, Title: "Fewer main windows", When: func() bool { ws := m.Active(); return ws != nil && ws.mode == Master && ws.MainCount() > 1 }, Run: func() tea.Cmd { return m.SetMainCount(-1) }},
		{ID: "layout.split", Group: GroupLayout, Title: "Flip split", When: func() bool { return hasTiles() && m.Active().mode == Dwindle }, Run: m.FlipSplit},
		{ID: "layout.master", Group: GroupLayout, Title: "Main column", When: func() bool { return hasTiles() && m.Active().mode != Master }, Run: func() tea.Cmd { return m.SetLayout(Master) }},
		{ID: "select.all", Group: GroupWindows, Title: "Select all", Detail: "Select all text in this window", When: m.selects, Run: m.selectAll},
		{ID: "notify.tray", Group: GroupNotifications, Title: "Notifications", Run: m.ToggleTray},
		{ID: "notify.clear", Group: GroupNotifications, Title: "Clear notifications", When: func() bool { return len(m.notes) > 0 }, Run: m.ClearNotifications},
		{ID: "notify.silence", Group: GroupNotifications, Title: "Silence notifications", Text: m.silenceTitle, Run: m.ToggleSilence},
	}
	for i := 1; i <= 9; i++ {
		n := i
		out = append(out, Command{ID: "workspace." + strconv.Itoa(n), Group: GroupSpaces, Title: "Space " + strconv.Itoa(n), When: func() bool { return len(m.spaces) > 1 && n <= len(m.spaces) && n-1 != m.active }, Run: func() tea.Cmd { return m.Switch(n - 1) }})
	}
	return out
}

// Sets where the commands the app contributes come from, asked each time they are listed or run and taking precedence over the built in ones
func (m *Model) SetCommandSource(source func() []Command) { m.commandSource = source }

// Every command, the app's first
func (m *Model) Commands() []Command {
	app := m.appCommands()
	out := make([]Command, 0, len(app)+40)
	out = append(out, app...)
	out = append(out, m.builtin()...)
	return out
}

// appCommands returns the commands that the app contributes now, or nil when no source is set.
func (m *Model) appCommands() []Command {
	if m.commandSource == nil {
		return nil
	}
	return m.commandSource()
}

// commandOf returns the command with the ID from app, the app commands that the caller fetched once, and otherwise from the manager
// commands, without joining the two lists.
func (m *Model) commandOf(app []Command, id string) (Command, bool) {
	if c, ok := commandIn(app, id); ok {
		return c, true
	}
	return commandIn(m.builtin(), id)
}

// command returns the command with the ID, and an app command wins over a manager command with the same ID.
func (m *Model) command(id string) (Command, bool) { return m.commandOf(m.appCommands(), id) }

// Command with the id among the commands, the first of them that has it
func commandIn(commands []Command, id string) (Command, bool) {
	for _, c := range commands {
		if c.ID == id {
			return c, true
		}
	}
	return Command{}, false
}

// Runs the command with the id, nil when none applies
func (m *Model) Run(id string) tea.Cmd {
	if c, ok := m.command(id); ok && c.Ready() {
		return c.Run()
	}
	return nil
}

// Keys returns the keymap that the manager uses to dispatch keys and paint legends.
func (m *Model) Keys() *keys.Map { return m.keys }

// Replaces the keymap, every legend drawn from the one before drawn again
func (m *Model) SetKeys(km *keys.Map) {
	if km != nil {
		m.keys = km
		m.look++
		km.SetShiftApart(m.kittyKeys)
	}
}

// dispatch fires the first ready action bound to the key in the target contexts, and reports whether it fired an action.
func (m *Model) dispatch(target *entry, msg tea.KeyPressMsg) (tea.Cmd, bool) {
	ctxs := contextsOf(target.card)
	floating := target == m.overlay || target.host != nil
	grab := raw(target.card)
	// A floating card moves and closes with the palette keys, unless it takes every key as typed, like a key recorder. slices.Clip keeps
	// the card's own context list unchanged
	if floating && !grab && !slices.Contains(ctxs, keys.Palette) {
		ctxs = append(slices.Clip(ctxs), keys.Palette)
	}
	// The app's commands are asked for once for the key, on the first action bound to it, not once for every action
	var app []Command
	asked := false
	for _, id := range m.keys.Lookup(ctxs, msg) {
		a, _ := m.keys.Action(id)
		if grab && !slices.Contains(ctxs, a.Context) && !passes(target.card, msg) {
			continue
		}
		if m.overlay != nil && a.Context == keys.Global && !a.Overlay {
			continue
		}
		if floating && (id == "palette.close" || id == "panel.close") && !closesItself(target.card) {
			if b, steps := target.card.(Backer); steps && id == "palette.close" && b.Back() {
				return nil, true
			}
			if target.host != nil {
				return m.Detach(target.card), true
			}
			return m.Dismiss(), true
		}
		if !asked {
			app, asked = m.appCommands(), true
		}
		if c, ok := m.commandOf(app, id); ok {
			if !c.Ready() {
				continue
			}
			return c.Run(), true
		}
		// An action in a card context that the card does not answer leaves the key to the next bound action
		if !slices.Contains(ctxs, a.Context) || !answers(target.card, id) {
			continue
		}
		return m.send(target, ActionMsg{ID: id}), true
	}
	return nil, false
}

// Fire runs the command with that ID, or fires the action at the overlay or the focused card.
func (m *Model) Fire(id string) tea.Cmd {
	if c, ok := m.command(id); ok {
		if !c.Ready() {
			return m.nudge()
		}
		return c.Run()
	}
	target := m.overlay
	if target == nil {
		target = m.focused()
	}
	if target == nil {
		return nil
	}
	return m.send(target, ActionMsg{ID: id})
}

// Command ids the palette remembers at most
const maxRecent = 12

// Moves the id to the front of the recently used list
func (m *Model) remember(id string) {
	if i := slices.Index(m.recent, id); i >= 0 {
		m.recent = slices.Delete(m.recent, i, i+1)
	}
	m.recent = append([]string{id}, m.recent...)
	if len(m.recent) > maxRecent {
		m.recent = m.recent[:maxRecent]
	}
}

// OpenPalette opens the palette over the titled ready commands and the focused card actions, each under its heading. The recently used
// commands come first, then the app commands, then the actions that the focused window answers under its kind, then the manager
// commands. A command that the app marks Last closes the rows under its heading. When the palette is open, OpenPalette closes it.
func (m *Model) OpenPalette() tea.Cmd {
	if _, open := m.Overlay().(*Palette); open {
		return m.Dismiss()
	}
	var items, kit, last []Item
	listed := map[string]bool{}
	list := func(into *[]Item, commands []Command) {
		for _, c := range commands {
			if !c.Ready() || listed[c.ID] || c.Title == "" {
				continue
			}
			listed[c.ID] = true
			id, run := c.ID, c.Run
			detail := lang.Copy("command", c.ID, "detail", c.Detail)
			if a, ok := m.keys.Action(id); ok && detail == "" {
				detail = a.DocText()
			}
			it := Item{ID: id, Title: c.TitleText(), Detail: detail, Group: c.Group, Keys: m.keys.Reach(id), Run: func() tea.Cmd { m.remember(id); return run() }}
			if c.Last {
				last = append(last, it)
				continue
			}
			*into = append(*into, it)
		}
	}
	if m.commandSource != nil {
		list(&items, m.commandSource())
	}
	list(&kit, m.builtin())
	// A Last command goes after the last row with the same heading, or after every app row when no row has that heading
	for _, it := range last {
		at := len(items)
		for i := len(items) - 1; i >= 0; i-- {
			if items[i].Group == it.Group {
				at = i + 1
				break
			}
		}
		items = slices.Insert(items, at, it)
	}
	if e := m.focused(); e != nil {
		card := shown(e.card)
		kind := card.Title()
		if k, ok := card.(Kinded); ok {
			kind = k.Kind()
		}
		for _, a := range m.keys.InContexts(contextsOf(e.card)) {
			if a.Quiet || a.Context == keys.Global || listed[a.ID] || !answers(card, a.ID) {
				continue
			}
			listed[a.ID] = true
			id := a.ID
			items = append(items, Item{ID: id, Title: strs.Capital(a.LabelText()), Detail: a.DocText(), Group: kind, Keys: m.keys.Reach(id),
				Run: func() tea.Cmd { m.remember(id); return m.send(e, ActionMsg{ID: id}) }})
		}
	}
	items = append(items, kit...)
	var recent []Item
	for _, id := range m.recent {
		if at := slices.IndexFunc(items, func(it Item) bool { return it.ID == id }); at >= 0 && len(recent) < recentShown {
			again := items[at]
			again.Group, again.Again = GroupRecent, true
			recent = append(recent, again)
		}
	}
	return m.ShowOverlay(NewPalette(m.theme, append(recent, items...)))
}

// shown returns the card that shows for c: the active tab when c is a tab group, otherwise c itself.
func shown(c Card) Card {
	if g, ok := c.(*Tabs); ok {
		return g.current()
	}
	return c
}
