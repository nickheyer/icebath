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

// Column is a table column: its title, how its cells align, its share of the spare width, and its rank among the columns that leave a
// width too narrow for every column. A table never cuts a cell. Every column it shows is as wide as its widest cell and its title, and a
// column that does not fit leaves whole.
type Column struct {
	Title string
	// Flex is the column's share of the width that the shown columns leave spare. A column without a share is as wide as its widest cell
	// or its title, whichever is wider.
	Flex int
	// Right aligns the cells to the right, for numbers.
	Right bool
	// Rank orders the columns that leave when the width cannot fit every column at its natural width. The column with the lowest rank
	// leaves first, and of two columns with one rank the later column leaves first, so a table without ranks loses its columns from the
	// last toward the first. Zero is the default rank. A column that should leave before the default, such as a long free-text column, has
	// a negative rank, and a column that should outlast the default has a positive rank. The first column, and every column ranked Stays,
	// never leaves. A left column's cells are not lost: a list shows them first in the selected row's detail pane, and a static table shows
	// them under each row (LeftCells).
	Rank int
}

// Stays is the rank for a column that never leaves, such as a list's name column after a mark column. A staying column wider than its
// share of the width wraps its cells over more lines. The first column always stays.
const Stays = math.MaxInt

// Edit is the selected row's cell that is being typed into in place: its text with the caret at a rune offset, shown selected until the
// first keystroke.
type Edit struct {
	Col      int
	Text     string
	Cursor   int
	Selected bool
}

// ColumnGap is the number of blank columns between two cells in a row.
const ColumnGap = 3

// Titled reports whether any column has a title, so a table with these columns has a row of titles above its rows.
func Titled(cols []Column) bool {
	return slices.ContainsFunc(cols, func(c Column) bool { return c.Title != "" })
}

// Columns returns the columns fitted to cells width columns wide over the rows (Spread).
func Columns(cols []Column, rows [][]string, width int) Layout {
	return Spread(cols, Natural(cols, rows), width)
}

// Widths returns the width of every cell.
func Widths(cells []string) []int {
	out := make([]int, len(cells))
	for i, cell := range cells {
		out[i] = ansi.StringWidth(cell)
	}
	return out
}

// Natural returns each column's natural width over the rows: its title's width in capitals or its widest cell's width, whichever is
// larger.
func Natural(cols []Column, rows [][]string) []int {
	cells := make([][]int, len(rows))
	for i, r := range rows {
		cells[i] = Widths(r[:min(len(r), len(cols))])
	}
	return Widest(cols, cells)
}

// Widest returns each column's natural width from cell widths measured beforehand row by row: its title's width in capitals or its
// widest cell's width, whichever is larger. A long table measures each cell once and lays its columns out again from those widths. The
// title is measured in capitals because the titles row shows it that way, and a capital can be wider than its small letter.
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

// Layout is a table's columns fitted to a width.
type Layout struct {
	// Xs has each column's left edge, counted from the first cell, and Widths has its width. A column without width takes no room in a row,
	// not even the gap before it, so the next column starts where it would have started. A column that left has no width, and neither has
	// a column without a title, cells or a share of the spare width.
	Xs, Widths []int
	// Left marks the columns that left because the width cannot fit them. A column without a title or cells never counts as left.
	Left []bool
}

// Gone reports whether any column left the width.
func (l Layout) Gone() bool { return slices.Contains(l.Left, true) }

// Spread fits the columns, at the natural widths that Natural or Widest gave them, into cells width columns wide. While the columns do not
// fit, they leave whole one by one in rank order (Column.Rank). If the columns that stay are still wider than the width, their widest column
// narrows until they fit and wraps its cells over more lines. The flex columns share the width that the columns leave spare. Which columns leave depends on the width and the natural widths only, so it is the same for every row.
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
	// The staying columns narrow until they fit, the widest first and each down to the next widest at most, so the width goes from the
	// columns with the most to spare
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

// span returns the columns a row takes with the columns in at the widths: their widths and a column gap between every two columns that take
// room. A column takes room when it has width or a share of the spare width.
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

// Height returns the number of lines that a row takes with its columns at the widths: one, and more where a cell is wider than its column
// and wraps in it. Sizes has the cells' widths measured beforehand, so only a cell wider than its column is wrapped to count its lines.
// It counts the lines exactly the way Grid.Lines paints them.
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

// LeftCells returns a row's cells in the left columns, laid out in width cells: first the untitled columns' cells, each wrapped on its own
// lines, then the other cells as labeled values under their column titles (Facts). Empty cells are left out.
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

// Table renders a read-only table, such as a report: the titles, then the rows, each starting at column zero. Every cell shows whole: a
// cell wider than its staying column wraps over more lines, and each left column's cells show under their row, set in by space.Lead
// (LeftCells).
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

// Mark says how a table row is painted.
type Mark int

const (
	// A row like the others
	Plain Mark = iota
	// The selected row, lit
	Lit
	// An unfocused table's selected row, only marked: its cursor dim and its text bold, without a lit background
	Held
)

// ink is a line kind's style, rendered once: the lead before the first cell on a row's first line, the lead on the row's other lines, which
// has no mark, the gap between two cells, and the sequences that open and close one line of text in the style. Open and close are empty
// when the style paints nothing.
type ink struct {
	style lipgloss.Style
	lead  string
	more  string
	gap   string
	open  string
	close string
	base  sgrState
}

// inkOf renders the style's lead, gap and line sequences once. The lead serves every line of a row until a mark gives the first line its
// own lead.
func inkOf(st lipgloss.Style, lead, gap string) ink {
	in := ink{style: st, lead: lead, more: lead, gap: st.Render(gap)}
	probe := st.Render("x")
	if at := strings.IndexByte(probe, 'x'); at > 0 {
		in.open, in.close = probe[:at], probe[at+1:]
		in.base.feed(in.open)
	}
	return in
}

// paint returns text in the ink exactly the way Paint paints it. One line of text, which every cell is, goes between the sequences that open
// and close a line in the style, and each full or partial reset inside it restores the ink. Paint paints any other text.
func (in ink) paint(text string) string {
	if in.open == "" || strings.ContainsAny(text, "\n\r\t") {
		return Paint(in.style, text)
	}
	return in.open + reapplySGR(text, in.base) + in.close
}

// Grid is a table at column widths laid out beforehand, which paints each row on its own in styles made once. A long table paints only
// its visible rows, and its columns, measured over every row, stay still while it scrolls. Each line is width columns: lead columns before
// the first cell, with the selected row's mark in their first column on the row's first line, then the cells. A cell wider than its column
// wraps in it, so its row takes more lines. A lit row's background runs the full width on every line of the row.
type Grid struct {
	cols   []Column
	widths []int
	lead   int
	width  int
	t      theme.Theme
	// last is the last column with room, and first is the first column with room, -1 when no column has room
	last, first int
	// head is the titles' ink, and inks has each row mark's ink.
	head ink
	inks [3]ink
	// field is the edit box's look around the typed cell, and chosen is its look while the typed text shows selected, so the next key
	// replaces it. editLead is the lit row's lead without its last blank, which the box takes when the first cell is typed into, editMore
	// is that lead on the row's other lines, and editGap is the lit row's column gap without the blank that the box takes
	field, chosen lipgloss.Style
	editLead      string
	editMore      string
	editGap       string
}

// NewGrid returns a grid for the columns at the widths from Columns or Spread. Lead is the number of columns before the first cell, and
// width is every line's width with the lead.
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
		// The cursor fills the mark column, and a cursor glyph wider than the column, which only a style file can set, is left out so the
		// cells never move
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

// editPad is the number of blank columns inside the box around a cell being typed into, on each side of the cell. The box takes them from
// the column gaps beside the cell, or from the lead before the first cell, so the cell's text never moves when typing starts or stops.
const editPad = 1

// Titles returns the lines above the rows: the column titles in capitals, dim, the same look as a group heading. A title wider than its
// column, which happens only to a staying column narrowed to the width, wraps in it over more lines. It returns none when no column has a
// title.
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

// Lines returns a row's lines painted as marked, the cell that the edit names shown as it is being typed into on the lit row. A row takes
// one line, and more where a cell is wider than its column and wraps in it (Height counts them). Every line of the row has the row's look,
// and only the first line has the row's mark.
func (g *Grid) Lines(cells []string, mark Mark, edit *Edit) []string {
	if len(g.cols) == 0 || g.width <= 0 {
		return []string{""}
	}
	if mark != Lit {
		return g.lines(cells, g.inks[min(max(mark, Plain), Held)], nil)
	}
	// The lit row paints every cell in its own color, so a cell tinted for the plain rows still reads on the steel behind it
	plain := make([]string, len(cells))
	for j, cell := range cells {
		plain[j] = ansi.Strip(cell)
	}
	return g.lines(plain, g.inks[Lit], edit)
}

// Height returns the number of lines that Lines paints a row's cells in at the grid's column widths.
func (g *Grid) Height(cells []string) int {
	return Height(cells, Widths(cells[:min(len(cells), len(g.widths))]), g.widths)
}

// EditSpot returns where the edit's caret shows in a row that takes tall lines: its column, counted from the line's first column, and its
// line in the row. The typed text shows in the edit's column, or across every shown column when that column left the width.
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

// editBox returns the edit box's first column and the box's width: the edit's column at its width, or, for a left column, the first shown
// column with the width of every shown column and the gaps between them. It returns -1 when no column shows.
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

// typed is a cell's visible typed text: its visible lines, the caret's line among them and the caret's column in cells, counted from the
// cell's first column.
type typed struct {
	lines    []string
	row, col int
}

// editView lays out the edit's text in a cell width columns wide and tall lines high. The caret stays visible and takes its own cell. A
// single line scrolls sideways around the caret, the way every single-line field scrolls, so moving the caret reaches every character.
// Several lines break the text into lines of the cell's width less the caret's cell and show the lines around the caret's line.
func editView(ed Edit, width, tall int) typed {
	runes := []rune(strings.ReplaceAll(ed.Text, "\n", " "))
	at := min(max(ed.Cursor, 0), len(runes))
	room := max(width-1, 1)
	if tall <= 1 {
		// The field's view scrolls sideways: the text before the caret keeps its last room cells visible and the text after it fills the
		// rest, which splits the text at the view's edges and cuts nothing out of it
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

// lines returns a row's lines of cells in the ink, each cell padded to its column and wrapped in it when it is wider. The cell that the
// edit names shows in a box with its caret over every line of the row, the box reaching editPad columns past the cell on each side into
// the gaps beside it, so the typed text has a blank inside the box before it and after it. While the text that the next key replaces shows
// selected, the full box shows in the selected look without a caret. A cell without a column gap or lead before it to take a blank from
// starts its box at the cell.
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
	// The row keeps its own cells' height while a cell is typed into, so nothing under it moves
	widths, last := g.widths, g.last
	editAt := -1
	var box typed
	if ed != nil {
		at, width := g.editBox(*ed)
		if at >= 0 && at != ed.Col {
			// The edit's column left the width, so the box spans every shown column on its own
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

// line returns a row's line k: the row's lead, which has the row's mark on the first line only, then each shown cell's part on that line,
// padded to its column, and the edit's box over a typed cell. The line is padded to the grid's width in the ink.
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
				// The box takes one blank from the gap after the typed cell, or from the gap before it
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

// mdAlign is how a markdown table's column aligns its cells.
type mdAlign int

const (
	mdLeft mdAlign = iota
	mdCenter
	mdRight
)

// mdColumnLeast is a markdown table column's narrowest width, unless its cells are narrower. A table that does not fit with
// every column at that width shows its rows as labeled values instead.
const mdColumnLeast = 8

// layTable returns a markdown table's lines at most width cells wide, and false when its columns do not fit at their narrowest. The
// header's styled cells come first in bold, and under them, while the table has rows, a rule set apart by space.Gap blank rows above and
// below. The columns are ColumnGap apart with the theme's border line in the middle of each gap, which runs through the header's gap rows
// and crosses the rule, so every cell has a blank between its text and a line. Each cell wraps inside its column, and a column wider than
// the room shrinks, the widest first, down to mdColumnLeast or its widest cell.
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
	// The border's parts draw the lines when each part is one cell wide, which every built-in border's parts are, and ASCII marks draw
	// them otherwise
	rule, dash, cross := t.Border.Left, t.Border.Top, t.Border.Middle
	if ansi.StringWidth(rule) != 1 || ansi.StringWidth(dash) != 1 || ansi.StringWidth(cross) != 1 {
		rule, dash, cross = "|", "-", "+"
	}
	left := (ColumnGap - 1) / 2
	right := ColumnGap - 1 - left
	between := strings.Repeat(" ", left) + tinted(rule, t.Steel, false) + strings.Repeat(" ", right)
	// lines returns a row's lines, each cell wrapped in its column and aligned in it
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
			// A link that wraps over two of the cell's lines ends on each line, so no other cell's text on that row falls inside it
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

// aligned returns text padded to width cells with the column's alignment.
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

// nextShown returns the first column after column i that has width, and -1 when no column after it has width.
func nextShown(widths []int, i int) int {
	for j := i + 1; j < len(widths); j++ {
		if widths[j] > 0 {
			return j
		}
	}
	return -1
}
