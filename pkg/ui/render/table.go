package render

import (
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Column is a table column and how its cells align.
type Column struct {
	Title string
	// Share of spare width the column takes, zero fitting it to its content
	Flex int
	// Right aligns the cells, for numbers
	Right bool
	// Max caps the column's width, unlimited when zero
	Max int
	// Whole marks a column of sentences, which are never cut: a list shows the column only at a width that fits all its cells whole
	Whole bool
}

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

// TableHead is the number of rows a table with column titles spends above its first row: the row of titles.
const TableHead = 1

// Head returns the number of rows above the first row in a table with these columns, none when no column has a title.
func Head(cols []Column) int {
	for _, c := range cols {
		if c.Title != "" {
			return TableHead
		}
	}
	return 0
}

// Narrowest a flex column shrinks to before columns are dropped from the right
const minFlex = 8

// Columns returns each column's left edge, counted from the first cell, and its width, for cells that take width columns. A column dropped
// from the right to fit has no width.
func Columns(cols []Column, rows [][]string, width int) (xs, widths []int) {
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

// Natural returns each column's width over the rows before fitting: its title's width or its widest cell's width, whichever is larger,
// kept to its Max.
func Natural(cols []Column, rows [][]string) []int {
	cells := make([][]int, len(rows))
	for i, r := range rows {
		cells[i] = Widths(r[:min(len(r), len(cols))])
	}
	return Widest(cols, cells)
}

// Widest returns each column's width before fitting, from cell widths measured beforehand row by row: its title's width or its widest
// cell's width, whichever is larger, kept to its Max. A long table measures each cell once and lays its columns out again from those
// widths.
func Widest(cols []Column, cells [][]int) []int {
	widths := make([]int, len(cols))
	for i, c := range cols {
		widths[i] = ansi.StringWidth(c.Title)
	}
	for _, r := range cells {
		for i, n := range r[:min(len(r), len(widths))] {
			widths[i] = max(widths[i], n)
		}
	}
	for i, c := range cols {
		if c.Max > 0 {
			widths[i] = min(widths[i], c.Max)
		}
	}
	return widths
}

// Spread fits the columns, at the widths Natural or Widest gave them, into cells width columns wide. It returns each column's left edge,
// counted from the first cell, and its width. A column dropped from the right to fit has no width.
func Spread(cols []Column, natural []int, width int) (xs, widths []int) {
	widths = slices.Clone(natural)
	kept := len(cols)
	for ; kept > 1; kept-- {
		if fit(cols[:kept], widths[:kept], width) {
			break
		}
	}
	if kept == 1 && !fit(cols[:1], widths[:1], width) {
		widths[0] = max(width, 1)
	}
	for i := kept; i < len(cols); i++ {
		widths[i] = 0
	}
	xs = make([]int, len(cols))
	x := 0
	for i := range cols {
		xs[i] = x
		if i < kept {
			x += widths[i] + ColumnGap
		}
	}
	return xs, widths
}

// Fits the columns into avail by growing or shrinking flex columns, reporting whether they fit
func fit(cols []Column, widths []int, avail int) bool {
	total := ColumnGap * (len(cols) - 1)
	flex, shrinkable := 0, 0
	for i, c := range cols {
		total += widths[i]
		if c.Flex > 0 {
			flex += c.Flex
			shrinkable += max(widths[i]-minFlex, 0)
		}
	}
	if total <= avail {
		if spare := avail - total; flex > 0 {
			for i, c := range cols {
				if c.Flex > 0 {
					widths[i] += spare * c.Flex / flex
				}
			}
		}
		return true
	}
	over := total - avail
	if shrinkable < over {
		return false
	}
	for i, c := range cols {
		if c.Flex == 0 || over <= 0 {
			continue
		}
		cut := min(over, max(widths[i]-minFlex, 0))
		widths[i] -= cut
		over -= cut
	}
	return true
}

// Table renders a read-only table, such as a report: the titles, then the rows. Each row starts at column zero.
func Table(cols []Column, rows [][]string, width int, t theme.Theme) string {
	if len(cols) == 0 || width <= 0 {
		return ""
	}
	_, widths := Columns(cols, rows, width)
	g := NewGrid(cols, widths, 0, width, t)
	lines := g.Titles()
	for _, r := range rows {
		lines = append(lines, g.Row(r, Plain, nil))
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

// ink is a line kind's style, rendered once: the lead before the first cell, the gap between two cells, and the sequences that open and
// close one line of text in the style. Open and close are empty when the style paints nothing.
type ink struct {
	style lipgloss.Style
	lead  string
	gap   string
	open  string
	close string
}

// inkOf renders the style's lead, gap and line sequences once.
func inkOf(st lipgloss.Style, lead, gap string) ink {
	in := ink{style: st, lead: lead, gap: st.Render(gap)}
	probe := st.Render("x")
	if at := strings.IndexByte(probe, 'x'); at > 0 {
		in.open, in.close = probe[:at], probe[at+1:]
	}
	return in
}

// paint returns text in the ink exactly the way Paint paints it. One line of text, which every cell is, goes between the sequences that open
// and close a line in the style, and each reset inside it opens the style again. Paint paints any other text.
func (in ink) paint(text string) string {
	if in.open == "" || strings.ContainsAny(text, "\n\r\t") {
		return Paint(in.style, text)
	}
	text = strings.ReplaceAll(text, "\x1b[0m", "\x1b[m")
	return in.open + strings.ReplaceAll(text, "\x1b[m", "\x1b[m"+in.open) + in.close
}

// Grid is a table at column widths laid out beforehand, which paints each line on its own in styles made once. A long table paints only
// its visible rows, and its columns, measured over every row, stay still while it scrolls. Each line is width columns: lead columns before
// the first cell, with the selected row's mark in their first column, then the cells. A lit row's background runs the full width.
type Grid struct {
	cols   []Column
	widths []int
	lead   int
	width  int
	t      theme.Theme
	// Last column with room
	last int
	// head is the titles' ink, and inks has each row mark's ink.
	head  ink
	inks  [3]ink
	field lipgloss.Style
	// Text of the cell typed into while the text the next key replaces shows selected
	chosen lipgloss.Style
}

// NewGrid returns a grid for the columns at the widths from Columns or Spread. Lead is the number of columns before the first cell, and
// width is every line's width with the lead.
func NewGrid(cols []Column, widths []int, lead, width int, t theme.Theme) *Grid {
	g := &Grid{cols: cols, widths: widths, lead: max(lead, 0), width: width, t: t}
	for i := range cols {
		if widths[i] > 0 {
			g.last = i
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
	if g.lead > 0 {
		rest := strings.Repeat(" ", g.lead-1)
		g.inks[Lit].lead = mark.Render(t.Glyphs.Cursor) + sel.Render(rest)
		g.inks[Held].lead = lipgloss.NewStyle().Foreground(t.TextDim).Render(t.Glyphs.Cursor) + body.Render(rest)
	}
	g.field = lipgloss.NewStyle().Foreground(t.Ice).Background(t.Bg).Bold(true)
	g.chosen = lipgloss.NewStyle().Foreground(t.Bg).Background(t.Ice).Bold(true)
	return g
}

// Titles returns the line above the rows: the column titles in capitals, dim, the same look as a group heading. It returns none when no
// column has a title.
func (g *Grid) Titles() []string {
	if len(g.cols) == 0 || g.width <= 0 || Head(g.cols) == 0 {
		return nil
	}
	titles := make([]string, len(g.cols))
	for i, c := range g.cols {
		titles[i] = lang.Upper(c.Title)
	}
	return []string{g.line(titles, g.head, nil)}
}

// Row returns the line of a row painted as marked, the cell the edit names shown as it is being typed into on the lit row.
func (g *Grid) Row(cells []string, mark Mark, edit *Edit) string {
	if len(g.cols) == 0 || g.width <= 0 {
		return ""
	}
	if mark != Lit {
		return g.line(cells, g.inks[min(max(mark, Plain), Held)], nil)
	}
	// The lit row paints every cell in its own color, so a cell tinted for the plain rows still reads on the steel behind it
	plain := make([]string, len(cells))
	for j, cell := range cells {
		plain[j] = ansi.Strip(cell)
	}
	return g.line(plain, g.inks[Lit], edit)
}

// One line of cells in the ink, each cut or padded to its column, the edit cell with its caret
func (g *Grid) line(cells []string, in ink, ed *Edit) string {
	t := g.t
	var sb strings.Builder
	sb.WriteString(in.lead)
	for i, c := range g.cols {
		if g.widths[i] == 0 {
			continue
		}
		cell := ""
		if i < len(cells) {
			cell = cells[i]
		}
		if ed != nil && ed.Col == i {
			runes := []rune(strings.ReplaceAll(ed.Text, "\n", " "))
			at := min(max(ed.Cursor, 0), len(runes))
			before, after := string(runes[:at]), string(runes[at:])
			room := max(g.widths[i]-1, 1)
			if n := ansi.StringWidth(before); n > room {
				before = ansi.TruncateLeft(before, n-room, "")
			}
			after = ansi.Truncate(after, max(room-ansi.StringWidth(before), 0), "")
			pad := g.widths[i] - ansi.StringWidth(before) - ansi.StringWidth(after) - 1
			if ed.Selected && ed.Text != "" {
				sb.WriteString(g.chosen.Render(before + after))
				sb.WriteString(g.field.Render(t.Glyphs.Caret))
			} else {
				sb.WriteString(g.field.Render(before + t.Glyphs.Caret + after))
			}
			sb.WriteString(g.field.Render(strings.Repeat(" ", max(pad, 0))))
		} else {
			cell = Truncate(cell, g.widths[i], t)
			pad := g.widths[i] - ansi.StringWidth(cell)
			if c.Right {
				cell = strings.Repeat(" ", pad) + cell
			} else {
				cell += strings.Repeat(" ", pad)
			}
			sb.WriteString(in.paint(cell))
		}
		if i < g.last {
			sb.WriteString(in.gap)
		}
	}
	out := sb.String()
	if pad := g.width - ansi.StringWidth(out); pad > 0 {
		out += in.paint(strings.Repeat(" ", pad))
	}
	return ansi.Truncate(out, g.width, "")
}
