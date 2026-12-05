package wm

import (
	"image/color"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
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
)

// Spring the selection highlight glides between rows with, quick enough to keep up with a held key
var highlightSpring = anim.Spring{Frequency: 26, Damping: 1}

// One row the palette offers
type Item struct {
	ID     string
	Title  string
	Detail string
	Keys   string
	// Heading the row is listed under while nothing is typed, the rows of one heading coming together. Typed text finds the row by the
	// heading too. No headings show when no row names one
	Group string
	// Second listing of a row, as under a heading of the rows used last: left out once text is typed, and out of the count
	Again bool
	Run   func() tea.Cmd
}

// Words for the rows a scrolled picker or table hides above and below, in the language of the window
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

// One line of the sheet: a match, the heading of a group, or the gap above a heading
type line struct {
	// Match the line shows, -1 for a heading or a gap
	match int
	// Heading the line shows, empty for a match or a gap
	head string
}

// What typed text is matched against in a row, lowered once when the rows are put in: its title as letters and as text, its title led by
// its heading with the letters the heading and the space after it take, and its detail
type itemKey struct {
	title, led []rune
	lowered    string
	lead       int
	detail     string
}

// Fuzzy picker of the commands typed into from the bar field with its matches hanging below
type Palette struct {
	theme theme.Theme
	items []Item
	// What typed text is matched against in each row, by the place of the row
	keys []itemKey
	// Text typed into the field, edited with the keys every field shares
	input   *field.Field
	matches []scored
	sel     int
	// Lines of the sheet, the matches with the headings and gaps between their groups, and the line each match is shown on
	lines []line
	at    []int
	// Text the matches were last made for: other text puts the selection back on the first match
	asked string
	// First line shown, kept so the list scrolls only when the selection leaves it or the wheel turns
	top  int
	w    int
	rows int
	// Row of the highlight, gliding after the selection
	hl    anim.Value
	glide bool
	// Count of the times the matches were made, which what is drawn from them is kept by
	made uint64
	// Match lines before each line of the sheet, so the rows scrolled out of view are counted without walking every line
	before []int
	// Widths and wrapped details measured from the rows, which are put in once
	measured struct {
		ok           bool
		names, wants int
		// Lines the longest detail wraps to at each width the rows were laid out at, the sheet as the bar sizes it and the rows beside
		// a scrollbar two columns narrower
		under map[int]int
	}
	// Match rows as last drawn, by the place of the match among the matches
	drawn []paletteRow
	// Count of the themes put on the palette
	look uint64
	// Whether the matches scroll beside a scrollbar at the last view, its cells as last drawn, and one past the row of its thumb held
	// through a drag, zero between drags
	barred  bool
	bar     paletteBar
	barHeld int
}

// Cells of the scrollbar beside the matches as last drawn, with the scrollbar and the look they were drawn for
type paletteBar struct {
	at   render.Scrollbar
	look uint64
	col  []string
}

// Match row as last drawn and what it was drawn for
type paletteRow struct {
	made            uint64
	look            uint64
	selected, terse bool
	w, names        int
	text            string
}

// Puts the theme on the palette, every row drawn again
func (p *Palette) setTheme(t theme.Theme) {
	p.theme = t
	p.look++
}

// Builds a palette over the items
func NewPalette(t theme.Theme, items []Item) *Palette {
	p := &Palette{theme: t, items: items, input: field.New(""), hl: anim.NewValueWith(0, highlightSpring)}
	p.index()
	p.filter()
	return p
}

// Lowers what typed text is matched against in every row once, as the rows are put in, so a key typed scores the rows without making
// their text again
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

// Row the highlight is painted on
func (p *Palette) highlightRow() int {
	if !p.glide {
		return p.lineOf(p.sel) - p.top
	}
	return int(math.Round(p.hl.Pos))
}

// Line the match is shown on, the first for a match there is none of
func (p *Palette) lineOf(match int) int {
	if match < 0 || match >= len(p.at) {
		return 0
	}
	return p.at[match]
}

// Match on the line, false for a heading, a gap and a line past the last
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

// Rows the sheet under the field wants, the matches and the detail of the lit row where the rows leave theirs out, none while there is
// no row
func (p *Palette) Rows() int {
	if len(p.items) == 0 {
		return 0
	}
	return max(len(p.lines), 1) + p.under()
}

// Tells the palette the columns its rows get, before its rows are counted
func (p *Palette) Measure(w int) { p.w = w }

// Widest the titles of the rows that carry a detail run, where the details start, held under the widest a name column grows
func (p *Palette) names() int {
	p.measure()
	return p.measured.names
}

// rowWidth returns the columns a row takes to show its mark column, its title, its detail past the name column and its keys whole.
func rowWidth(it Item, names int) int {
	w := ansi.StringWidth(it.Title)
	if it.Detail != "" {
		w = max(w, names) + 2 + ansi.StringWidth(it.Detail)
	}
	if it.Keys != "" {
		w += 2 + ansi.StringWidth(it.Keys)
	}
	return space.Lead + w
}

// Columns the rows want so that every one of them shows whole, whatever is typed
func (p *Palette) Wants() int {
	p.measure()
	return p.measured.wants
}

// Reports whether the rows leave their details out because one of them could not show its own whole: a detail is whole or gone, and
// the one of the lit row is then said under the rows
func (p *Palette) terse() bool {
	return p.w > 0 && p.Wants() > p.w
}

// Lines under the rows the detail of the lit row is said on where the rows leave theirs out: as many as the longest one wraps to, so
// the sheet keeps its height as the selection moves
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
			lines = max(lines, len(strings.Split(ansi.Wordwrap(it.Detail, max(p.w-space.Lead, 1), ""), "\n")))
		}
	}
	// The widths of a sheet resized many times are let go of together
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

// Input returns the query in w columns, scrolled to keep the caret in view, and the caret's column.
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

// Words of a query lowered into letters, made once for every row the query is scored against
func terms(query string) [][]rune {
	var out [][]rune
	for _, term := range strings.Fields(strings.ToLower(query)) {
		out = append(out, []rune(term))
	}
	return out
}

// Scores the words of a query against the letters of a lowered text and reports the matched positions, false when the text does not hold
// them. Each word must run through the text letter by letter, a letter that does not follow the one before it having to start a word, so
// "wfl" finds "Windows Focus left" and a few letters scattered through a sentence find nothing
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

// Best run of one query word through the text, nil when it has none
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

// Matches of the typed text, scored against what each row was lowered to as it was put in, the query lowered once for every row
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
		// Words of the heading find the row as well, under every row found by its title alone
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
	// The best match of other text is the first, wherever the selection was
	if p.Query() != p.asked {
		p.asked, p.sel, p.top = p.Query(), 0, 0
	}
	if p.sel >= len(p.matches) {
		p.sel = max(0, len(p.matches)-1)
	}
	p.arrange()
	p.reveal()
}

// Lays the matches out as lines, one each, with a heading over every group and a gap between groups while nothing is typed and a row
// names a heading
func (p *Palette) arrange() {
	p.lines = p.lines[:0]
	p.at = slices.Grow(p.at[:0], len(p.matches))[:len(p.matches)]
	grouped := strings.TrimSpace(p.Query()) == "" && slices.ContainsFunc(p.matches, func(m scored) bool { return m.item.Group != "" })
	for i, m := range p.matches {
		if grouped && (i == 0 || m.item.Group != p.matches[i-1].item.Group) {
			if i > 0 {
				p.lines = append(p.lines, line{match: -1})
			}
			p.lines = append(p.lines, line{match: -1, head: m.item.Group})
		}
		p.at[i] = len(p.lines)
		p.lines = append(p.lines, line{match: i})
	}
	p.before = slices.Grow(p.before[:0], len(p.lines)+1)
	count := 0
	for _, l := range p.lines {
		p.before = append(p.before, count)
		if l.match >= 0 {
			count++
		}
	}
	p.before = append(p.before, count)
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
		case p.barred && msg.X >= p.w && msg.Y >= 0 && msg.Y < p.limit():
			p.pressBar(msg.Y)
		case p.onRow(msg.Y):
			p.sel, _ = p.matchAt(p.top + msg.Y)
			return p, p.pick()
		}
	case tea.MouseMotionMsg:
		switch {
		case p.barHeld > 0 && msg.Button == tea.MouseLeft:
			p.scroll(p.scrollbar().DragTo(msg.Y, p.barHeld-1)-p.top, -1)
		case msg.Button == tea.MouseNone:
			p.barHeld = 0
			if msg.X >= 0 && msg.X < p.w && p.onRow(msg.Y) {
				p.sel, _ = p.matchAt(p.top + msg.Y)
			}
		}
	case tea.MouseReleaseMsg:
		p.barHeld = 0
	case tea.MouseWheelMsg:
		switch msg.Button {
		case tea.MouseWheelDown:
			p.scroll(1, msg.Y)
		case tea.MouseWheelUp:
			p.scroll(-1, msg.Y)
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
	p.reveal()
}

// Reports whether content row y shows a match
func (p *Palette) onRow(y int) bool {
	_, ok := p.matchAt(p.top + y)
	return y >= 0 && y < p.limit() && ok
}

// Scrolls the list by d rows under a still pointer at row y, the highlight staying on the row under it, otherwise on the nearest match in
// view
func (p *Palette) scroll(d, y int) {
	if len(p.matches) == 0 {
		return
	}
	limit := p.limit()
	p.top = min(max(p.top+d, 0), max(len(p.lines)-limit, 0))
	if p.onRow(y) {
		p.sel, _ = p.matchAt(p.top + y)
		return
	}
	at, end := p.lineOf(p.sel), min(p.top+limit, len(p.lines))
	switch {
	case at < p.top:
		for at = p.top; at < end; at++ {
			if match, ok := p.matchAt(at); ok {
				p.sel = match
				return
			}
		}
	case at >= end:
		for at = end - 1; at >= p.top; at-- {
			if match, ok := p.matchAt(at); ok {
				p.sel = match
				return
			}
		}
	}
}

// Scrolls the least that keeps the selection in view within the lines the matches fill, the heading over the first row of a group
// coming into view with it
func (p *Palette) reveal() {
	limit := p.limit()
	at := p.lineOf(p.sel)
	first := at
	if at > 0 && p.lines[at-1].head != "" && limit > 1 {
		first = at - 1
	}
	if first < p.top {
		p.top = first
	}
	if at >= p.top+limit {
		p.top = at - limit + 1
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

// Lays the sheet out for rows rw columns wide: whether the rows leave their details out, the lines under them the lit row's detail takes,
// the rows the matches get and the first line in view
func (p *Palette) fit(rw, h int, listing bool) (terse bool, under int) {
	p.w = rw
	terse = p.terse()
	if listing {
		under = p.under()
	}
	p.rows = h - under
	p.reveal()
	return terse, under
}

// Scrollbar beside the matches in view
func (p *Palette) scrollbar() render.Scrollbar {
	return render.Scrollbar{Height: p.limit(), Total: len(p.lines), Offset: p.top, Visible: p.limit()}
}

// Cells of the scrollbar beside the matches, drawn again only once where the matches stand, how many lines they take or the look changed
func (p *Palette) barCells() []string {
	bar := p.scrollbar()
	if d := &p.bar; d.col == nil || d.look != p.look || !d.at.Same(bar) {
		*d = paletteBar{at: bar, look: p.look, col: bar.Column(p.theme)}
	}
	return p.bar.col
}

// Pages the matches for a click on a cap of the scrollbar, and takes hold of its thumb for one on its track, the highlight kept on a
// match in view
func (p *Palette) pressBar(y int) {
	bar := p.scrollbar()
	switch hit, _ := bar.Hit(y); hit {
	case render.ScrollPageUp:
		p.scroll(-max(p.limit()-1, 1), -1)
	case render.ScrollPageDown:
		p.scroll(max(p.limit()-1, 1), -1)
	case render.ScrollJump:
		p.barHeld = bar.Grab(y) + 1
		p.scroll(bar.DragTo(y, p.barHeld-1)-p.top, -1)
	}
}

// Match rows of the sheet, the input itself painted in the field. Matches that run past the rows scroll beside a scrollbar in the last
// two columns, on a sheet wide enough for one
func (p *Palette) View(w, h int) string {
	listing := len(p.items) > 0
	terse, under := p.fit(w, h, listing)
	p.barred = listing && len(p.matches) > 0 && w >= render.ScrollbarWidth && len(p.lines) > p.limit()
	if p.barred {
		terse, under = p.fit(w-space.Rail, h, listing)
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
		lit := p.top + p.highlightRow()
		// The details start in one column, past the longest name of every row, so the column stays where it is as the rows scroll
		names := p.names()
		plain := lipgloss.NewStyle().Background(t.Surface)
		for at := p.top; at < len(p.lines) && at < p.top+p.limit(); at++ {
			switch l := p.lines[at]; {
			case l.match >= 0:
				lines = append(lines, p.rowAt(l.match, at == lit, rw, names, terse))
			case l.head != "":
				head := ansi.Truncate(lang.Upper(l.head), max(rw-space.Lead, 1), ellipsis)
				lines = append(lines, plain.Render(strings.Repeat(" ", space.Lead))+plain.Foreground(t.TextDim).Bold(true).Render(head)+
					plain.Render(strings.Repeat(" ", max(rw-space.Lead-ansi.StringWidth(head), 0))))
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
			said = strings.Split(ansi.Wordwrap(it.Detail, max(rw-space.Lead, 1), ""), "\n")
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

// Row of match i, drawn again only when the matches were made again, the theme changed or the row is lit, cut or measured otherwise, so a
// highlight gliding over the rows draws only the rows it leaves and reaches
func (p *Palette) rowAt(i int, selected bool, w, names int, terse bool) string {
	if len(p.drawn) != len(p.matches) {
		p.drawn = slices.Grow(p.drawn[:0], len(p.matches))[:len(p.matches)]
	}
	d := &p.drawn[i]
	if d.made == p.made && d.look == p.look && d.selected == selected && d.terse == terse && d.w == w && d.names == names {
		return d.text
	}
	*d = paletteRow{made: p.made, look: p.look, selected: selected, terse: terse, w: w, names: names, text: p.row(p.matches[i], selected, w, names, terse)}
	return d.text
}

// row returns one match row w wide: the mark column with the notch while selected, the title at the lead column with its hits lit, the
// detail dimmed in a column that starts past names cells of name unless the rows leave theirs out, and the keys ending at the last column.
func (p *Palette) row(m scored, selected bool, w, names int, terse bool) string {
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
	lead := base.Render(strings.Repeat(" ", space.Lead))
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
	right := ""
	if m.item.Keys != "" {
		right = base.Foreground(key).Render(m.item.Keys)
	}
	detail := ""
	if m.item.Detail != "" && !terse {
		gap := max(names-ansi.StringWidth(m.item.Title), 0) + 2
		detail = base.Render(strings.Repeat(" ", gap)) + base.Foreground(dim).Render(m.item.Detail)
	}
	rw := ansi.StringWidth(right)
	avail := w - space.Lead - rw
	if rw > 0 {
		avail -= 2
	}
	left := ansi.Truncate(title+detail, max(avail, 1), ellipsis)
	pad := max(w-space.Lead-ansi.StringWidth(left)-rw, 1)
	line := lead + left + base.Render(strings.Repeat(" ", pad)) + right
	return ansi.Truncate(line, w, "")
}

// Action the palette lists and the keymap fires, the manager's own or one the app registers
type Command struct {
	ID    string
	Title string
	// Title at the moment it is shown, for a title that follows the language of the application
	Text func() string
	// What it does in a few words, shown beside the title: the description of the key action of its id when empty
	Detail string
	// Heading the palette lists it under, the commands of one heading together in the order they come
	Group string
	// Reports whether the command applies right now, always when nil
	When func() bool
	// Listed under every other command, where the way out of the application belongs
	Last bool
	Run  func() tea.Cmd
}

// Reports whether the command applies right now
func (c Command) Ready() bool { return c.When == nil || c.When() }

// TitleText is the title of the command in the language of the application, the title it carries when the application has none
func (c Command) TitleText() string {
	if c.Text != nil {
		return c.Text()
	}
	return lang.Copy("command", c.ID, "title", c.Title)
}

// Headings the palette lists the manager's own commands under, and the one over the commands used last. What the focused window
// answers is listed under its kind, such as Session
const (
	GroupRecent  = "Recent"
	GroupWindows = "Windows"
	GroupTabs    = "Tabs"
	GroupLayout  = "Layout"
	GroupSpaces  = "Spaces"
)

// Rows of the commands used last the palette lists first
const recentShown = 5

// Commands the manager answers on its own, before those the app registered. Each reads the manager as it is when it is asked or run, so
// the list is made once
func (m *Model) builtin() []Command {
	if m.builtins == nil {
		m.builtins = m.ownCommands()
	}
	return m.builtins
}

// The manager's own commands, made for builtin
func (m *Model) ownCommands() []Command {
	hasTiles := func() bool { return m.Active() != nil && len(m.Active().tiles) > 1 }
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
		{ID: "window.focus.left", Group: GroupWindows, Title: "Focus left", When: hasFocus, Run: func() tea.Cmd { return m.FocusDir(Left) }},
		{ID: "window.focus.right", Group: GroupWindows, Title: "Focus right", When: hasFocus, Run: func() tea.Cmd { return m.FocusDir(Right) }},
		{ID: "window.focus.up", Group: GroupWindows, Title: "Focus up", When: hasFocus, Run: func() tea.Cmd { return m.FocusDir(Up) }},
		{ID: "window.focus.down", Group: GroupWindows, Title: "Focus down", When: hasFocus, Run: func() tea.Cmd { return m.FocusDir(Down) }},
		{ID: "window.cycle", Group: GroupWindows, Title: "Focus next", When: hasFocus, Run: func() tea.Cmd { return m.Cycle(1) }},
		{ID: "window.cycle.back", Group: GroupWindows, Title: "Focus previous", When: hasFocus, Run: func() tea.Cmd { return m.Cycle(-1) }},
		{ID: "window.move.left", Group: GroupWindows, Title: "Move left", When: hasFocus, Run: func() tea.Cmd { return m.Move(Left) }},
		{ID: "window.move.right", Group: GroupWindows, Title: "Move right", When: hasFocus, Run: func() tea.Cmd { return m.Move(Right) }},
		{ID: "window.move.up", Group: GroupWindows, Title: "Move up", When: hasFocus, Run: func() tea.Cmd { return m.Move(Up) }},
		{ID: "window.move.down", Group: GroupWindows, Title: "Move down", When: hasFocus, Run: func() tea.Cmd { return m.Move(Down) }},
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
		{ID: "layout.reset", Group: GroupLayout, Title: "Reset sizes", When: func() bool { return m.Active() != nil }, Run: m.ResetLayout},
		{ID: "layout.toggle", Group: GroupLayout, Title: "Switch layout", When: func() bool { return m.Active() != nil }, Run: m.ToggleLayout},
		{ID: "layout.dwindle", Group: GroupLayout, Title: "Spiral", When: func() bool { ws := m.Active(); return ws != nil && ws.mode != Dwindle }, Run: func() tea.Cmd { return m.SetLayout(Dwindle) }},
		{ID: "layout.main.more", Group: GroupLayout, Title: "More main windows", When: func() bool { ws := m.Active(); return ws != nil && ws.mode == Master }, Run: func() tea.Cmd { return m.SetMainCount(1) }},
		{ID: "layout.main.fewer", Group: GroupLayout, Title: "Fewer main windows", When: func() bool { ws := m.Active(); return ws != nil && ws.mode == Master && ws.MainCount() > 1 }, Run: func() tea.Cmd { return m.SetMainCount(-1) }},
		{ID: "layout.split", Group: GroupLayout, Title: "Flip split", When: func() bool { ws := m.Active(); return ws != nil && ws.mode == Dwindle }, Run: m.FlipSplit},
		{ID: "layout.master", Group: GroupLayout, Title: "Main column", When: func() bool { ws := m.Active(); return ws != nil && ws.mode != Master }, Run: func() tea.Cmd { return m.SetLayout(Master) }},
		{ID: "select.all", Group: GroupWindows, Title: "Select all", Detail: "Select all the text of this window", When: m.selects, Run: m.selectAll},
	}
	for i := 1; i <= 9; i++ {
		n := i
		out = append(out, Command{ID: "workspace." + strconv.Itoa(n), Group: GroupSpaces, Title: "Space " + strconv.Itoa(n), When: func() bool { return n <= len(m.spaces) }, Run: func() tea.Cmd { return m.Switch(n - 1) }})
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

// Commands the app contributes now, none without a source
func (m *Model) appCommands() []Command {
	if m.commandSource == nil {
		return nil
	}
	return m.commandSource()
}

// Command with the id among the app's commands as asked for once, otherwise among the manager's own, without joining the two lists
func (m *Model) commandOf(app []Command, id string) (Command, bool) {
	if c, ok := commandIn(app, id); ok {
		return c, true
	}
	return commandIn(m.builtin(), id)
}

// Command with the id, the app's over the manager's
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

// Keymap the manager dispatches keys and paints legends from
func (m *Model) Keys() *keys.Map { return m.keys }

// Replaces the keymap, every legend drawn from the one before drawn again
func (m *Model) SetKeys(km *keys.Map) {
	if km != nil {
		m.keys = km
		m.look++
		km.SetShiftApart(m.kittyKeys)
	}
}

// Fires the first ready action the key is bound to in the contexts of the target, reporting whether one was
func (m *Model) dispatch(target *entry, msg tea.KeyPressMsg) (tea.Cmd, bool) {
	ctxs := contextsOf(target.card)
	floating := target == m.overlay || target.host != nil
	grab := raw(target.card)
	// A floating card moves and closes with the palette keys, unless it takes every key as typed, as one recording a key does. The card's
	// own list is left as it is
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
		// An action of the card's contexts it has no use for leaves the key to the next action bound to it
		if !slices.Contains(ctxs, a.Context) || !answers(target.card, id) {
			continue
		}
		return m.send(target, ActionMsg{ID: id}), true
	}
	return nil, false
}

// Fires the action at the focused card, or runs the command of that id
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

// Opens the palette over titled ready commands and the focused card actions, each under its heading: the commands used last, the app's,
// what the focused window answers under its kind, then the manager's own. A command the app lists last ends the rows of its heading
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
	// A command listed last closes the rows of its own heading, the rows of the app when it names none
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

// Card that shows in the place of c: the active tab of a tab group, c itself otherwise
func shown(c Card) Card {
	if g, ok := c.(*Tabs); ok {
		return g.current()
	}
	return c
}
