package render

import (
	"cmp"
	"math"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Column configures a table column's title, flex weight, alignment, and drop priority when width is constrained.
type Column struct {
	Title string
	// Flex specifies the column's share of remaining width; 0 sizes the column to its title or widest cell.
	Flex int
	// Right right-aligns cell contents.
	Right bool
	// Rank controls column drop order when the table cannot fit all columns at natural width.
	// Lower ranks drop first (right-to-left on ties); columns at index 0 or ranked Stays never drop.
	// Dropped column values appear in detail panes or stacked below each row via LeftCells.
	Rank int
}

// Stays marks a column that is never dropped and instead wraps cell contents when narrowed.
const Stays = math.MaxInt

// Edit describes an inline cell edit state with text, rune cursor offset, and initial-selection flag.
type Edit struct {
	Col      int
	Text     string
	Cursor   int
	Selected bool
}

// ColumnGap is the number of space characters between adjacent table columns.
const ColumnGap = 3

// Titled reports whether any column defines a non-empty Title.
func Titled(cols []Column) bool {
	return slices.ContainsFunc(cols, func(c Column) bool { return c.Title != "" })
}

// Columns computes a Layout fitting cols and rows within width cells.
func Columns(cols []Column, rows [][]string, width int) Layout {
	return Spread(cols, Natural(cols, rows), width)
}

// Widths returns the display width in cells of each string in cells.
func Widths(cells []string) []int {
	out := make([]int, len(cells))
	for i, cell := range cells {
		out[i] = ansi.StringWidth(cell)
	}
	return out
}

// Natural returns each column's natural width as the max of its uppercase title and widest cell.
func Natural(cols []Column, rows [][]string) []int {
	cells := make([][]int, len(rows))
	for i, r := range rows {
		cells[i] = Widths(r[:min(len(r), len(cols))])
	}
	return Widest(cols, cells)
}

// Widest computes each column's natural width from pre-measured cell widths and uppercase column titles.
func Widest(cols []Column, cells [][]int) []int {
	widths := make([]int, len(cols))
	for i, c := range cols {
		widths[i] = ansi.StringWidth(lang.Upper(c.Title))
	}
	for _, r := range cells {
		for i, n := range r[:min(len(r), len(widths))] {
			widths[i] = max(widths[i], n)
		}
	}
	return widths
}

// Layout stores computed column X positions, widths, and dropped flags for a target table width.
type Layout struct {
	// Xs and Widths store each column's starting offset and width (0 for dropped or empty columns).
	Xs, Widths []int
	// Left marks columns dropped due to insufficient width.
	Left []bool
}

// Gone reports whether any column was dropped.
func (l Layout) Gone() bool { return slices.Contains(l.Left, true) }

// Spread fits columns with natural widths into width cells by dropping non-Stays columns in Rank order,
// narrowing remaining columns if still over budget, and distributing spare width across Flex columns.
func Spread(cols []Column, natural []int, width int) Layout {
	n := len(cols)
	lay := Layout{Xs: make([]int, n), Widths: make([]int, n), Left: make([]bool, n)}
	copy(lay.Widths, natural)
	width = max(width, 1)
	in := make([]bool, n)
	for i := range in {
		in[i] = true
	}
	order := make([]int, 0, n)
	for i := 1; i < n; i++ {
		if cols[i].Rank != Stays {
			order = append(order, i)
		}
	}
	slices.SortStableFunc(order, func(a, b int) int {
		if c := cmp.Compare(cols[a].Rank, cols[b].Rank); c != 0 {
			return c
		}
		return cmp.Compare(b, a)
	})
	const minFlexWidth = 12
	cappedSpan := func() int {
		capped := slices.Clone(lay.Widths)
		for j, c := range cols {
			if in[j] && c.Flex > 0 && capped[j] > minFlexWidth {
				capped[j] = minFlexWidth
			}
		}
		return span(cols, capped, in)
	}
	for _, i := range order {
		if span(cols, lay.Widths, in) <= width {
			break
		}
		if cols[i].Flex > 0 && cappedSpan() <= width {
			break
		}
		in[i], lay.Left[i] = false, lay.Widths[i] > 0
	}
	// First narrow Flex columns down toward minFlexWidth so Stays label columns are not crushed by one wide value cell.
	for over := span(cols, lay.Widths, in) - width; over > 0; over = span(cols, lay.Widths, in) - width {
		at := -1
		for i, w := range lay.Widths {
			if in[i] && cols[i].Flex > 0 && w > minFlexWidth && (at < 0 || w >= lay.Widths[at]) {
				at = i
			}
		}
		if at < 0 {
			break
		}
		next := minFlexWidth
		for i, w := range lay.Widths {
			if in[i] && cols[i].Flex > 0 && w < lay.Widths[at] && w > minFlexWidth {
				next = max(next, w)
			}
		}
		lay.Widths[at] -= max(min(over, lay.Widths[at]-next), 1)
	}
	// Narrow remaining columns widest-first down to the next widest column so width is taken proportionally.
	for over := span(cols, lay.Widths, in) - width; over > 0; over = span(cols, lay.Widths, in) - width {
		at := -1
		for i, w := range lay.Widths {
			if in[i] && w > 1 && (at < 0 || w >= lay.Widths[at]) {
				at = i
			}
		}
		if at < 0 {
			break
		}
		next := 1
		for i, w := range lay.Widths {
			if in[i] && w < lay.Widths[at] {
				next = max(next, w)
			}
		}
		lay.Widths[at] -= max(min(over, lay.Widths[at]-next), 1)
	}
	if spare := width - span(cols, lay.Widths, in); spare > 0 {
		flex := 0
		for i, c := range cols {
			if in[i] && c.Flex > 0 {
				flex += c.Flex
			}
		}
		for i, c := range cols {
			if in[i] && c.Flex > 0 {
				lay.Widths[i] += spare * c.Flex / flex
			}
		}
	}
	x := 0
	for i := range cols {
		if !in[i] {
			lay.Widths[i] = 0
		}
		lay.Xs[i] = x
		if lay.Widths[i] > 0 {
			x += lay.Widths[i] + ColumnGap
		}
	}
	return lay
}

// span returns total width occupied by active columns including ColumnGap separators.
func span(cols []Column, widths []int, in []bool) int {
	total, shown := 0, 0
	for i, c := range cols {
		if !in[i] {
			continue
		}
		if w := max(widths[i], 0); w > 0 || c.Flex > 0 {
			total += w
			shown++
		}
	}
	return total + ColumnGap*max(shown-1, 0)
}

// Height returns the rendered line count for a row given pre-measured cell sizes and column widths.
func Height(cells []string, sizes, widths []int) int {
	h := 1
	for i, w := range widths {
		if w <= 0 || i >= len(cells) || i >= len(sizes) || sizes[i] <= w {
			continue
		}
		h = max(h, len(wrapLines(cells[i], w)))
	}
	return h
}

// LeftCells formats a row's dropped column cells within width cells, rendering untitled cells first
// followed by titled cells as Fact pairs, omitting empty values.
func LeftCells(cols []Column, left []bool, cells []string, width int, t theme.Theme) []string {
	var plain []string
	var facts []Fact
	for i, c := range cols {
		if i >= len(left) || !left[i] || i >= len(cells) || ansi.StringWidth(cells[i]) == 0 {
			continue
		}
		if c.Title == "" {
			plain = append(plain, wrapLines(cells[i], max(width, 1))...)
			continue
		}
		facts = append(facts, Fact{Label: c.Title, Value: cells[i]})
	}
	return append(plain, Facts(facts, width, t)...)
}

// Table renders a static read-only table within width cells, wrapping cells in narrow columns
// and indenting dropped column values below each row.
func Table(cols []Column, rows [][]string, width int, t theme.Theme) string {
	if len(cols) == 0 || width <= 0 {
		return ""
	}
	lay := Columns(cols, rows, width)
	g := NewGrid(cols, lay.Widths, 0, width, t)
	lines := g.Titles()
	lead := strings.Repeat(" ", space.Lead)
	for _, r := range rows {
		lines = append(lines, g.Lines(r, Plain, nil)...)
		if !lay.Gone() {
			continue
		}
		for _, line := range LeftCells(cols, lay.Left, r, width-space.Lead, t) {
			lines = append(lines, lead+line)
		}
	}
	return strings.Join(lines, "\n")
}

// Mark selects the highlight state of a table row.
type Mark int

const (
	// Plain renders a normal unselected row.
	Plain Mark = iota
	// Lit renders the active selected row with a highlighted background.
	Lit
	// Held renders an unfocused selected row with a dim cursor and bold text.
	Held
)

// ink caches pre-rendered ANSI prefixes, gaps, and SGR wrap sequences for a row style.
type ink struct {
	style lipgloss.Style
	lead  string
	more  string
	gap   string
	open  string
	close string
	base  sgrState
}

// inkOf precomputes the lead, gap, and open/close SGR sequences for st.
func inkOf(st lipgloss.Style, lead, gap string) ink {
	in := ink{style: st, lead: lead, more: lead, gap: st.Render(gap)}
	probe := st.Render("x")
	if at := strings.IndexByte(probe, 'x'); at > 0 {
		in.open, in.close = probe[:at], probe[at+1:]
		in.base.feed(in.open)
	}
	return in
}

// paint wraps a single-line cell in the ink's precomputed SGR sequences, preserving inner resets.
func (in ink) paint(text string) string {
	if in.open == "" || strings.ContainsAny(text, "\n\r\t") {
		return Paint(in.style, text)
	}
	return in.open + reapplySGR(text, in.base) + in.close
}

// Grid renders individual table rows using precomputed column widths and cached row styles,
// supporting scrolling, selection marks, cell wrapping, and inline cell editing.
type Grid struct {
	cols   []Column
	widths []int
	lead   int
	width  int
	t      theme.Theme
	// first and last index the first and last visible columns, or -1 when none are visible.
	last, first int
	// head caches the header style; inks caches Plain, Lit, and Held row styles.
	head ink
	inks [3]ink
	// field and chosen style inline edit boxes; editLead, editMore, and editGap adjust padding around the edit box.
	field, chosen lipgloss.Style
	editLead      string
	editMore      string
	editGap       string
}

// NewGrid initializes a Grid for cols at precomputed widths with lead-column indentation and total row width.
func NewGrid(cols []Column, widths []int, lead, width int, t theme.Theme) *Grid {
	g := &Grid{cols: cols, widths: widths, lead: max(lead, 0), width: width, t: t, first: -1}
	for i := range cols {
		if widths[i] > 0 {
			g.last = i
			if g.first < 0 {
				g.first = i
			}
		}
	}
	gap := strings.Repeat(" ", ColumnGap)
	inked := func(st lipgloss.Style, lead string) ink { return inkOf(st, lead, gap) }
	head := lipgloss.NewStyle().Foreground(t.TextDim).Bold(true)
	body := lipgloss.NewStyle().Foreground(t.Text)
	sel := lipgloss.NewStyle().Foreground(t.On(t.Steel)).Background(t.Steel).Bold(true)
	mark := lipgloss.NewStyle().Foreground(t.Over(t.Steel, t.Ice)).Background(t.Steel).Bold(true)
	blank := strings.Repeat(" ", g.lead)
	g.head = inked(head, head.Render(blank))
	g.inks[Plain] = inked(body, body.Render(blank))
	g.inks[Lit] = inked(sel, sel.Render(blank))
	g.inks[Held] = inked(body.Bold(true), body.Render(blank))
	if g.lead >= space.Mark {
		// Fill the mark column with the cursor glyph, omitting oversized custom glyphs so cells stay aligned.
		cursor := t.Glyphs.Cursor
		if ansi.StringWidth(cursor) > space.Mark {
			cursor = ""
		}
		cursor += strings.Repeat(" ", space.Mark-ansi.StringWidth(cursor))
		rest := strings.Repeat(" ", g.lead-space.Mark)
		g.inks[Lit].lead = mark.Render(cursor) + sel.Render(rest)
		g.inks[Held].lead = lipgloss.NewStyle().Foreground(t.TextDim).Render(cursor) + body.Render(rest)
		if g.lead-space.Mark >= editPad {
			g.editLead = mark.Render(cursor) + sel.Render(rest[editPad:])
			g.editMore = sel.Render(blank[editPad:])
		}
	}
	g.field = lipgloss.NewStyle().Foreground(t.Ice).Background(t.Bg).Bold(true)
	g.chosen = lipgloss.NewStyle().Foreground(t.Bg).Background(t.Ice).Bold(true)
	g.editGap = sel.Render(strings.Repeat(" ", ColumnGap-editPad))
	return g
}

// editPad reserves 1 cell of padding inside the edit box by borrowing from adjacent gaps or lead.
const editPad = 1

// Titles returns the rendered uppercase column header lines, or nil when no column has a title.
func (g *Grid) Titles() []string {
	if len(g.cols) == 0 || g.width <= 0 || !Titled(g.cols) {
		return nil
	}
	titles := make([]string, len(g.cols))
	for i, c := range g.cols {
		titles[i] = lang.Upper(c.Title)
	}
	return g.lines(titles, g.head, nil)
}

// Lines renders a single row's wrapped lines with the specified Mark and optional inline Edit state.
func (g *Grid) Lines(cells []string, mark Mark, edit *Edit) []string {
	if len(g.cols) == 0 || g.width <= 0 {
		return []string{""}
	}
	if mark != Lit {
		return g.lines(cells, g.inks[min(max(mark, Plain), Held)], nil)
	}
	// Strip cell ANSI colors on the Lit row so text remains readable on the highlighted background.
	plain := make([]string, len(cells))
	for j, cell := range cells {
		plain[j] = ansi.Strip(cell)
	}
	return g.lines(plain, g.inks[Lit], edit)
}

// Height returns the rendered line count for a row at the grid's column widths.
func (g *Grid) Height(cells []string) int {
	return Height(cells, Widths(cells[:min(len(cells), len(g.widths))]), g.widths)
}

// EditSpot returns the (x, line) cursor offset for an inline Edit within a row of height tall.
func (g *Grid) EditSpot(ed Edit, tall int) (x, line int) {
	at, width := g.editBox(ed)
	if at < 0 {
		return -1, -1
	}
	shown := editView(ed, width, tall)
	xs := 0
	for i := range at {
		if g.widths[i] > 0 {
			xs += g.widths[i] + ColumnGap
		}
	}
	return g.lead + xs + shown.col, shown.row
}

// editBox returns the column index and width for rendering ed, spanning all visible columns if ed.Col was dropped.
func (g *Grid) editBox(ed Edit) (at, width int) {
	if ed.Col >= 0 && ed.Col < len(g.widths) && g.widths[ed.Col] > 0 {
		return ed.Col, g.widths[ed.Col]
	}
	if g.first < 0 {
		return -1, 0
	}
	width = -ColumnGap
	for _, w := range g.widths {
		if w > 0 {
			width += w + ColumnGap
		}
	}
	return g.first, width
}

// typed stores wrapped lines and cursor coordinates for an inline edit cell.
type typed struct {
	lines    []string
	row, col int
}

// editView lays out inline edit text within width columns and tall lines, scrolling horizontally
// on single-line rows or wrapping with vertical scroll on multi-line rows.
func editView(ed Edit, width, tall int) typed {
	runes := []rune(strings.ReplaceAll(ed.Text, "\n", " "))
	at := min(max(ed.Cursor, 0), len(runes))
	room := max(width-1, 1)
	if tall <= 1 {
		// Scroll single-line text horizontally around the cursor.
		before, after := string(runes[:at]), string(runes[at:])
		if n := ansi.StringWidth(before); n > room {
			before = ansi.TruncateLeft(before, n-room, "")
		}
		after = ansi.Truncate(after, max(room-ansi.StringWidth(before), 0), "")
		return typed{lines: []string{before + after}, col: ansi.StringWidth(before)}
	}
	var rows []string
	var line strings.Builder
	used, row, col := 0, 0, 0
	for i, r := range runes {
		w := ansi.StringWidth(string(r))
		if used > 0 && used+w > room {
			rows = append(rows, line.String())
			line.Reset()
			used = 0
		}
		if i == at {
			row, col = len(rows), used
		}
		line.WriteRune(r)
		used += w
	}
	if at == len(runes) {
		row, col = len(rows), used
	}
	rows = append(rows, line.String())
	top := max(row-tall+1, 0)
	shown := make([]string, tall)
	copy(shown, rows[top:])
	return typed{lines: shown, row: row - top, col: col}
}

// lines renders a row's cells, wrapping wide cells and overlaying the inline edit box on ed.Col
// using 1 cell of adjacent gap/lead padding so surrounding text stays aligned.
func (g *Grid) lines(cells []string, in ink, ed *Edit) []string {
	parts := make([][]string, len(g.cols))
	tall := 1
	for i := range g.cols {
		if g.widths[i] == 0 {
			continue
		}
		cell := ""
		if i < len(cells) {
			cell = cells[i]
		}
		parts[i] = []string{cell}
		if ansi.StringWidth(cell) > g.widths[i] {
			parts[i] = wrapLines(cell, g.widths[i])
		}
		tall = max(tall, len(parts[i]))
	}
	// Keep the row height fixed during inline editing so following rows do not shift.
	widths, last := g.widths, g.last
	editAt := -1
	var box typed
	if ed != nil {
		at, width := g.editBox(*ed)
		if at >= 0 && at != ed.Col {
			// Span all visible columns when the edited column was dropped.
			widths = make([]int, len(g.widths))
			widths[at], last = width, at
		}
		if at >= 0 {
			editAt, box = at, editView(*ed, width, tall)
		}
	}
	out := make([]string, tall)
	for k := range out {
		out[k] = g.line(parts, k, in, widths, last, editAt, ed, box)
	}
	return out
}

// line renders row line k with its mark/lead, aligned cells or edit box, and full-width background padding.
func (g *Grid) line(parts [][]string, k int, in ink, widths []int, last, editAt int, ed *Edit, box typed) string {
	first := slices.IndexFunc(widths, func(w int) bool { return w > 0 })
	var sb strings.Builder
	switch {
	case editAt >= 0 && editAt == first && g.editLead != "" && k == 0:
		sb.WriteString(g.editLead)
	case editAt >= 0 && editAt == first && g.editLead != "":
		sb.WriteString(g.editMore)
	case k == 0:
		sb.WriteString(in.lead)
	default:
		sb.WriteString(in.more)
	}
	opened := false
	for i, c := range g.cols {
		if widths[i] == 0 {
			continue
		}
		if i == editAt {
			chosen := ed.Selected && ed.Text != ""
			look := g.field
			if chosen {
				look = g.chosen
			}
			if i != first || g.editLead != "" {
				sb.WriteString(look.Render(strings.Repeat(" ", editPad)))
			}
			text := box.lines[k]
			pad := widths[i] - ansi.StringWidth(text)
			sb.WriteString(look.Render(text + strings.Repeat(" ", max(pad, 0)+editPad)))
			opened = true
		} else {
			cell := ""
			if k < len(parts[i]) {
				cell = parts[i][k]
			}
			pad := strings.Repeat(" ", max(widths[i]-ansi.StringWidth(cell), 0))
			if c.Right {
				cell = pad + cell
			} else {
				cell += pad
			}
			sb.WriteString(in.paint(cell))
		}
		if i < last {
			switch {
			case opened, nextShown(widths, i) == editAt:
				// Borrow one space from the gap adjacent to the edit box.
				sb.WriteString(g.editGap)
				opened = false
			default:
				sb.WriteString(in.gap)
			}
		}
	}
	out := sb.String()
	if pad := g.width - ansi.StringWidth(out); pad > 0 {
		out += in.paint(strings.Repeat(" ", pad))
	}
	return out
}

// mdAlign specifies alignment for a markdown table column.
type mdAlign int

const (
	mdLeft mdAlign = iota
	mdCenter
	mdRight
)

// mdColumnLeast is the minimum width for shrinking markdown table columns before falling back to stacked layout.
const mdColumnLeast = 8

// layTable renders a markdown table within width cells, returning false if columns cannot fit at mdColumnLeast.
// It draws bold headers, a themed rule separator, and wrapped aligned cells.
func layTable(aligns []mdAlign, head []string, rows [][]string, width int, t theme.Theme) ([]string, bool) {
	n := len(aligns)
	if n == 0 {
		return nil, true
	}
	widths := make([]int, n)
	for _, r := range append([][]string{head}, rows...) {
		for j := range min(len(r), n) {
			for line := range strings.SplitSeq(r[j], "\n") {
				widths[j] = max(widths[j], ansi.StringWidth(line))
			}
		}
	}
	total := ColumnGap * (n - 1)
	for _, w := range widths {
		total += w
	}
	floors := make([]int, n)
	for j, w := range widths {
		floors[j] = min(w, mdColumnLeast)
	}
	for total > width {
		at := -1
		for j := range widths {
			if widths[j] > floors[j] && (at < 0 || widths[j] > widths[at]) {
				at = j
			}
		}
		if at < 0 {
			return nil, false
		}
		widths[at]--
		total--
	}
	// Use theme border glyphs when single-cell wide, otherwise fall back to ASCII.
	rule, dash, cross := t.Border.Left, t.Border.Top, t.Border.Middle
	if ansi.StringWidth(rule) != 1 || ansi.StringWidth(dash) != 1 || ansi.StringWidth(cross) != 1 {
		rule, dash, cross = "|", "-", "+"
	}
	left := (ColumnGap - 1) / 2
	right := ColumnGap - 1 - left
	between := strings.Repeat(" ", left) + tinted(rule, t.Steel, false) + strings.Repeat(" ", right)
	// lines wraps and aligns each cell in a row.
	lines := func(cells []string, bold bool) []string {
		parts := make([][]string, n)
		tall := 1
		for j := range n {
			cell := ""
			if j < len(cells) {
				cell = cells[j]
			}
			if bold {
				cell = Paint(lipgloss.NewStyle().Bold(true), cell)
			}
			// Split hyperlinks across wrapped lines so links do not bleed into adjacent columns.
			parts[j] = strings.Split(splitLinks(strings.Join(wrapLines(cell, max(widths[j], 1)), "\n")), "\n")
			tall = max(tall, len(parts[j]))
		}
		out := make([]string, tall)
		for k := range out {
			var b strings.Builder
			for j := range n {
				if j > 0 {
					b.WriteString(between)
				}
				part := ""
				if k < len(parts[j]) {
					part = parts[j][k]
				}
				b.WriteString(aligned(part, widths[j], aligns[j]))
			}
			out[k] = b.String()
		}
		return out
	}
	out := lines(head, true)
	if len(rows) == 0 {
		return out, true
	}
	var gap, ruled strings.Builder
	for j, w := range widths {
		if j > 0 {
			gap.WriteString(between)
			ruled.WriteString(tinted(strings.Repeat(dash, left)+cross+strings.Repeat(dash, right), t.Steel, false))
		}
		gap.WriteString(strings.Repeat(" ", w))
		ruled.WriteString(tinted(strings.Repeat(dash, w), t.Steel, false))
	}
	for range space.Gap {
		out = append(out, gap.String())
	}
	out = append(out, ruled.String())
	for range space.Gap {
		out = append(out, gap.String())
	}
	for _, r := range rows {
		out = append(out, lines(r, false)...)
	}
	return out, true
}

// aligned pads text to width cells according to align.
func aligned(text string, width int, align mdAlign) string {
	pad := max(width-ansi.StringWidth(text), 0)
	switch align {
	case mdRight:
		return strings.Repeat(" ", pad) + text
	case mdCenter:
		return strings.Repeat(" ", pad/2) + text + strings.Repeat(" ", pad-pad/2)
	}
	return text + strings.Repeat(" ", pad)
}

// nextShown returns the next visible column index after i, or -1 if none.
func nextShown(widths []int, i int) int {
	for j := i + 1; j < len(widths); j++ {
		if widths[j] > 0 {
			return j
		}
	}
	return -1
}
