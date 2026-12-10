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

// highlightSpring animates selection highlight movement between palette rows.
var highlightSpring = anim.Spring{Frequency: 26, Damping: 1}

// Item represents a single entry in the command palette.
type Item struct {
	ID     string
	Title  string
	Detail string
	Keys   string
	// Group sets the section heading when the query is empty and also participates in search matching.
	Group string
	// Again marks duplicate entries (such as Recent items) that are hidden once a query is entered.
	Again bool
	Run   func() tea.Cmd
}

// HiddenText formats the scroll indicator for hidden rows above and below the viewport.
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

// line represents one display row in the palette sheet: a match line, group heading, or spacer.
type line struct {
	// match is the index in matches, or -1 for headings and spacers.
	match int
	// part is the wrapped line index within a match.
	part int
	// head is the uppercased group heading text, or empty.
	head string
}

// itemKey stores pre-lowercased title, group-prefixed title, and detail strings for fast matching.
type itemKey struct {
	title, led []rune
	lowered    string
	lead       int
	detail     string
}

// Palette is a fuzzy command picker docked beneath the top bar search field.
type Palette struct {
	theme theme.Theme
	items []Item
	// keys stores pre-lowercased match text for each item.
	keys []itemKey
	// input stores the query text field.
	input   *field.Field
	matches []scored
	sel     int
	// lines stores arranged display rows; at maps each match index to its first line; arrangedW is the layout width.
	lines     []line
	at        []int
	arrangedW int
	// asked stores the last query so changing queries resets selection to the top.
	asked string
	// top is the first visible line index.
	top  int
	w    int
	rows int
	// hl animates the highlight row.
	hl    anim.Value
	glide bool
	// made increments on each filter pass to invalidate row caches.
	made uint64
	// before stores cumulative match counts before each line for fast HiddenText calculation.
	before []int
	// measured caches column widths and wrapped detail line counts.
	measured struct {
		ok           bool
		names, wants int
		// under caches max wrapped detail lines by row width.
		under map[int]int
	}
	// drawn caches rendered match lines by match index.
	drawn []paletteRow
	// look increments on theme changes.
	look uint64
	// barred reports whether a scrollbar is currently shown.
	barred   bool
	bar      paletteBar
	grip     render.Grip
	turns    *wheel.Wheel
	revealOn bool
}

// paletteBar caches rendered scrollbar cells for the palette.
type paletteBar struct {
	at   render.Scrollbar
	look uint64
	col  []string
}

// paletteRow caches rendered lines for a single palette match.
type paletteRow struct {
	made            uint64
	look            uint64
	selected, terse bool
	w, names        int
	lines           []string
}

// setTheme updates the palette theme and invalidates cached rows.
func (p *Palette) setTheme(t theme.Theme) {
	p.theme = t
	p.look++
}

// NewPalette creates a Palette populated with items.
func NewPalette(t theme.Theme, items []Item) *Palette {
	p := &Palette{theme: t, items: items, input: field.New(""), hl: anim.NewValueWith(0, highlightSpring), revealOn: true}
	p.index()
	p.filter()
	return p
}

// index precomputes lowercased titles and details for all items.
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

// Animate advances the selection highlight animation toward the selected row.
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

// highlightRow returns the viewport-relative row index of the animated highlight.
func (p *Palette) highlightRow() int {
	if !p.glide {
		return p.lineOf(p.sel) - p.top
	}
	return int(math.Round(p.hl.Pos))
}

// lineOf returns the first sheet line index for match, or 0.
func (p *Palette) lineOf(match int) int {
	if match < 0 || match >= len(p.at) {
		return 0
	}
	return p.at[match]
}

// matchAt returns the match index on line at, or false for headings/spacers/out-of-bounds.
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

// Contexts returns active keymap contexts with Palette ahead of Text.
func (p *Palette) Contexts() []string {
	return []string{keys.Palette, keys.Text}
}

// Query returns the current search query.
func (p *Palette) Query() string { return p.input.Value() }

// measure computes and caches the name column width and maximum unsplit row width.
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

// Lit returns the currently selected Item, or false if no matches exist.
func (p *Palette) Lit() (Item, bool) {
	if p.sel < 0 || p.sel >= len(p.matches) {
		return Item{}, false
	}
	return p.matches[p.sel].item, true
}

// Status returns a HiddenText summary of matches scrolled off-screen, or "".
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

// Rows returns the total sheet height needed for matches plus any overflow detail pane.
func (p *Palette) Rows() int {
	if len(p.items) == 0 {
		return 0
	}
	return max(len(p.lines), 1) + p.under()
}

// Measure sets the row width (reserving space.Rail) and re-wraps lines if width changed.
func (p *Palette) Measure(w int) {
	p.w = rowsOf(w)
	if p.w != p.arrangedW {
		p.arrange()
	}
}

// rowsOf returns the usable row width after reserving the scrollbar rail.
func rowsOf(w int) int { return max(w-space.Rail, 1) }

// names returns the aligned detail column width, capped at paletteNames.
func (p *Palette) names() int {
	p.measure()
	return p.measured.names
}

// rowWidth returns the full single-line width of an item including padding, detail, and keys.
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

// Wants returns the width needed to display every row on one line without wrapping.
func (p *Palette) Wants() int {
	p.measure()
	return p.measured.wants
}

// terse reports whether details must move below the list because at least one row overflows p.w.
func (p *Palette) terse() bool {
	return p.w > 0 && p.Wants() > p.w
}

// under returns the reserved height below the list for the longest wrapped detail in terse mode.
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
	// Cap cached widths at 8 entries to bound memory across resizes.
	if p.measured.under == nil || len(p.measured.under) >= 8 {
		p.measured.under = map[int]int{}
	}
	p.measured.under[p.w] = lines
	return lines
}

// Tally returns the localized match count when a query is entered.
func (p *Palette) Tally() string {
	if strings.TrimSpace(p.Query()) == "" {
		return ""
	}
	return lang.N(len(p.matches), "%s found", "%s found", lang.Window().Number(len(p.matches)))
}

// Input renders the query text scrolled to keep the caret visible, returning the rendered string and caret column.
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

// terms splits query into lowercased rune slices by whitespace.
func terms(query string) [][]rune {
	var out [][]rune
	for _, term := range strings.Fields(strings.ToLower(query)) {
		out = append(out, []rune(term))
	}
	return out
}

// fuzzyIn scores all query terms against t, requiring each non-adjacent match to start a word.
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

// match finds the highest-scoring subsequence for q in t, or nil if unmatched.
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

// filter scores and sorts items against the current query.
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
		// Match against group+title with a penalty so direct title matches rank higher.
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
		// Boost exact and prefix title matches.
		switch {
		case q == "":
		case k.lowered == q:
			s += 2000
		case strings.HasPrefix(k.lowered, q):
			s += 1000
		}
		// Fall back to substring matching in Detail with the lowest rank.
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
	// Reset selection to the top match whenever the query changes.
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

// arrange lays out match lines, group headings, and spacers wrapped to p.w.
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

// textRoom returns the available text width in a w-column row after lead padding and trailing space.
func (p *Palette) textRoom(w int) int { return max(w-1-space.Lead, 1) }

// partsOf returns the number of wrapped lines occupied by match i.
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

// action handles palette navigation and delegates editing actions to the input field.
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

// onRow reports whether viewport row y displays a match.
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

// reveal scrolls the viewport minimally to keep the selected match (and its group heading) visible.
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

// pick executes the selected item's Run callback and dismisses the palette.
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

// fit lays out rows for width rw and height h, returning terse mode and reserved detail height.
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

// scrollbar builds the Scrollbar state for the visible match list.
func (p *Palette) scrollbar() render.Scrollbar {
	return p.grip.On(render.Scrollbar{Height: p.limit(), Total: len(p.lines), Offset: p.top, Visible: p.limit()})
}

// onBar reports whether content cell (x, y) is on the scrollbar rail.
func (p *Palette) onBar(x, y int) bool { return p.barred && x >= p.w && y >= 0 && y < p.limit() }

// Grabs reports whether (x, y) is on the scrollbar thumb.
func (p *Palette) Grabs(x, y int) bool { return p.onBar(x, y) && p.scrollbar().OnTrack(y) }

// Hover updates scrollbar hover state and reports whether visuals changed.
func (p *Palette) Hover(x, y int) bool { return p.grip.Hover(p.scrollbar(), y, p.onBar(x, y)) }

// barCells returns cached scrollbar column cells.
func (p *Palette) barCells() []string {
	bar := p.scrollbar()
	if d := &p.bar; d.col == nil || d.look != p.look || !d.at.Same(bar) {
		*d = paletteBar{at: bar, look: p.look, col: bar.Column(p.theme)}
	}
	return p.bar.col
}

// pressBar handles clicks on scrollbar arrows and track.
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

// View renders the palette match list, optional scrollbar, and terse detail pane.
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
		// Leave the sheet empty when no items exist.
	case len(p.matches) == 0:
		dim := lipgloss.NewStyle().Background(t.Surface).Foreground(t.TextDim)
		lines = append(lines, dim.Render(strings.Repeat(" ", space.Lead)+lang.T("Nothing matches.")))
	default:
		// Highlight all wrapped lines of the selected match.
		lit, ok := p.matchAt(p.top + p.highlightRow())
		if !ok {
			lit = -1
		}
		// Align details to a consistent column past the widest title.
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
	// Render the selected item's detail in the reserved lines below the list.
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

// paletteNames caps the aligned title column width before details.
const paletteNames = 24

// rowAt returns cached rendered lines for match i, rebuilding only when layout, theme, or selection state changes.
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

// row renders a match's wrapped lines with highlight styling, optional detail column, and keybindings.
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
	// Highlight matched query characters in runs.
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

// Command defines an executable action for the command palette and keymap.
type Command struct {
	ID    string
	Title string
	// Text dynamically supplies the localized title when set.
	Text func() string
	// Detail describes the command; defaults to the key action's documentation when empty.
	Detail string
	// Group sets the palette section heading.
	Group string
	// When reports whether the command is currently available (always when nil).
	When func() bool
	// Last places the command at the bottom of its group.
	Last bool
	Run  func() tea.Cmd
}

// Ready reports whether the command is currently available.
func (c Command) Ready() bool { return c.When == nil || c.When() }

// TitleText returns the localized command title using Text if set, or the language catalog.
func (c Command) TitleText() string {
	if c.Text != nil {
		return c.Text()
	}
	return lang.Copy("command", c.ID, "title", c.Title)
}

// Standard command palette group headings.
const (
	GroupRecent        = "Recent"
	GroupWindows       = "Windows"
	GroupTabs          = "Tabs"
	GroupLayout        = "Layout"
	GroupSpaces        = "Spaces"
	GroupNotifications = "Notifications"
)

// recentShown caps the number of recent items listed in the palette.
const recentShown = 5

// builtin returns cached built-in manager commands.
func (m *Model) builtin() []Command {
	if m.builtins == nil {
		m.builtins = m.ownCommands()
	}
	return m.builtins
}

// ownCommands builds the manager's built-in commands.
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

// SetCommandSource sets the provider callback for application commands.
func (m *Model) SetCommandSource(source func() []Command) { m.commandSource = source }

// Commands returns all application and built-in commands.
func (m *Model) Commands() []Command {
	app := m.appCommands()
	out := make([]Command, 0, len(app)+40)
	out = append(out, app...)
	out = append(out, m.builtin()...)
	return out
}

// appCommands invokes commandSource if configured.
func (m *Model) appCommands() []Command {
	if m.commandSource == nil {
		return nil
	}
	return m.commandSource()
}

// commandOf looks up id in app commands first, then built-in commands.
func (m *Model) commandOf(app []Command, id string) (Command, bool) {
	if c, ok := commandIn(app, id); ok {
		return c, true
	}
	return commandIn(m.builtin(), id)
}

// command looks up id in application and built-in commands.
func (m *Model) command(id string) (Command, bool) { return m.commandOf(m.appCommands(), id) }

// commandIn finds the first command with ID id.
func commandIn(commands []Command, id string) (Command, bool) {
	for _, c := range commands {
		if c.ID == id {
			return c, true
		}
	}
	return Command{}, false
}

// Run executes the command with ID id if ready.
func (m *Model) Run(id string) tea.Cmd {
	if c, ok := m.command(id); ok && c.Ready() {
		return c.Run()
	}
	return nil
}

// Keys returns the active keymap.
func (m *Model) Keys() *keys.Map { return m.keys }

// SetKeys replaces the keymap and invalidates legend caches.
func (m *Model) SetKeys(km *keys.Map) {
	if km != nil {
		m.keys = km
		m.look++
		km.SetShiftApart(m.kittyKeys)
	}
}

// dispatch executes the first ready action bound to msg in target's contexts.
func (m *Model) dispatch(target *entry, msg tea.KeyPressMsg) (tea.Cmd, bool) {
	ctxs := contextsOf(target.card)
	floating := target == m.overlay || target.host != nil
	grab := raw(target.card)
	// Floating cards accept palette close/navigation keys unless Raw; slices.Clip avoids mutating the card's slice.
	if floating && !grab && !slices.Contains(ctxs, keys.Palette) {
		ctxs = append(slices.Clip(ctxs), keys.Palette)
	}
	// Fetch app commands once per keypress on the first matched action.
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
		// Skip card actions that the card does not answer.
		if !slices.Contains(ctxs, a.Context) || !answers(target.card, id) {
			continue
		}
		return m.send(target, ActionMsg{ID: id}), true
	}
	return nil, false
}

// Fire runs command id or sends ActionMsg to the overlay or focused card.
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

// maxRecent caps the recent command history length.
const maxRecent = 12

// remember moves id to the front of the recent command list.
func (m *Model) remember(id string) {
	if i := slices.Index(m.recent, id); i >= 0 {
		m.recent = slices.Delete(m.recent, i, i+1)
	}
	m.recent = append([]string{id}, m.recent...)
	if len(m.recent) > maxRecent {
		m.recent = m.recent[:maxRecent]
	}
}

// OpenPalette toggles the command palette, populating recent, application, focused-card, and built-in commands.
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
	// Place Last commands at the end of their matching group (or end of app commands).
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

// shown unwraps Tabs to the active tab card.
func shown(c Card) Card {
	if g, ok := c.(*Tabs); ok {
		return g.current()
	}
	return c
}
