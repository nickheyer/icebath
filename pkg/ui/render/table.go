package render

import (
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Column of a table with how its cells align
type Column struct {
	Title string
	// Share of spare width the column takes, zero fitting it to its content
	Flex int
	// Right aligns the cells, for numbers
	Right bool
	// Largest width the column grows to, unlimited when zero
	Max int
	// Holds sentences, which are never cut: a list shows the column only at a width that holds every cell of it whole
	Whole bool
}

// Cell of the selected row being typed into in place, its text with the caret at a rune offset, shown selected until the first keystroke
type Edit struct {
	Col      int
	Text     string
	Cursor   int
	Selected bool
}

// Columns a table keeps clear of the left edge and between cells
const (
	tableGutter = 2
	tableGap    = 3
)

// Rows a table with column titles spends above its first row, the header and the rule under it
const TableHead = 2

// Rows the table of these columns spends above its first row, none when no column has a title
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

// Left edge and width of every column, zero for columns dropped from the right to fit
func Columns(cols []Column, rows [][]string, width int) (xs, widths []int) {
	return Spread(cols, Natural(cols, rows), width)
}

// Width of every cell
func Widths(cells []string) []int {
	out := make([]int, len(cells))
	for i, cell := range cells {
		out[i] = ansi.StringWidth(cell)
	}
	return out
}

// Width every column takes before it is fitted to a table, over the rows: the widest of its title and its cells, kept to its Max
func Natural(cols []Column, rows [][]string) []int {
	cells := make([][]int, len(rows))
	for i, r := range rows {
		cells[i] = Widths(r[:min(len(r), len(cols))])
	}
	return Widest(cols, cells)
}

// Width every column takes before it is fitted to a table, from the widths of the cells of its rows measured beforehand, row by row: the
// widest of its title and its cells, kept to its Max. A long table measures each cell once and lays its columns out again from those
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

// Left edge and width of every column at the width, from the widths Natural or Widest gave them, zero for columns dropped from the right
// to fit
func Spread(cols []Column, natural []int, width int) (xs, widths []int) {
	widths = slices.Clone(natural)
	avail := width - tableGutter - 1
	kept := len(cols)
	for ; kept > 1; kept-- {
		if fit(cols[:kept], widths[:kept], avail) {
			break
		}
	}
	if kept == 1 && !fit(cols[:1], widths[:1], avail) {
		widths[0] = max(avail, 1)
	}
	for i := kept; i < len(cols); i++ {
		widths[i] = 0
	}
	xs = make([]int, len(cols))
	x := tableGutter
	for i := range cols {
		xs[i] = x
		if i < kept {
			x += widths[i] + tableGap
		}
	}
	return xs, widths
}

// Fits the columns into avail by growing or shrinking flex columns, reporting whether they fit
func fit(cols []Column, widths []int, avail int) bool {
	total := tableGap * (len(cols) - 1)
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

// Renders the table with no row in hand, for rows only read such as a report
func Table(cols []Column, rows [][]string, width int, t theme.Theme) string {
	return table(cols, rows, width, -1, nil, nil, false, t)
}

// Renders the table with one cell of the selected row shown as it is being typed into
func TableEdit(cols []Column, rows [][]string, width int, selected int, edit *Edit, t theme.Theme) string {
	return table(cols, rows, width, selected, nil, edit, false, t)
}

// Renders the table with the cursor row lit and every other marked row tinted as part of the selection
func TableMarked(cols []Column, rows [][]string, width int, selected int, marked func(int) bool, edit *Edit, t theme.Theme) string {
	return table(cols, rows, width, selected, marked, edit, false, t)
}

// Renders the table of a list that does not have the keys: the row in hand only marked, its cursor dim and its text bold on no lit
// background
func TableResting(cols []Column, rows [][]string, width int, selected int, t theme.Theme) string {
	return table(cols, rows, width, selected, nil, nil, true, t)
}

// Table of the rows: the selected row lit, or only marked while the table rests, every other marked row tinted
func table(cols []Column, rows [][]string, width int, selected int, marked func(int) bool, edit *Edit, rest bool, t theme.Theme) string {
	if len(cols) == 0 || width <= 0 {
		return ""
	}
	_, widths := Columns(cols, rows, width)
	g := NewGrid(cols, widths, width, t)
	lines := g.Titles()
	for i, r := range rows {
		switch {
		case i != selected && marked != nil && marked(i):
			lines = append(lines, g.Row(r, Tinted, nil))
		case i != selected:
			lines = append(lines, g.Row(r, Plain, nil))
		case rest:
			lines = append(lines, g.Row(r, Held, nil))
		default:
			lines = append(lines, g.Row(r, Lit, edit))
		}
	}
	return strings.Join(lines, "\n")
}

// How a row of a table is painted
type Mark int

const (
	// A row like the others
	Plain Mark = iota
	// The row in hand, lit
	Lit
	// The row in hand of a table that does not have the keys, only marked: its cursor dim and its text bold on no lit background
	Held
	// A row of the selection beside the one in hand, tinted
	Tinted
)

// Style of the lines of one kind with the gutter that leads them and the gap between their cells, rendered once, and the sequences the
// style opens and closes one line of text with, learned once, empty for a style that paints nothing
type ink struct {
	style  lipgloss.Style
	gutter string
	gap    string
	open   string
	close  string
}

// Ink of the style with the gutter, its gap and the sequences it wraps one line of text in rendered once
func inkOf(st lipgloss.Style, gutter, gap string) ink {
	in := ink{style: st, gutter: gutter, gap: st.Render(gap)}
	probe := st.Render("x")
	if at := strings.IndexByte(probe, 'x'); at > 0 {
		in.open, in.close = probe[:at], probe[at+1:]
	}
	return in
}

// Text in the ink exactly as Paint paints it: one line of text, what every cell is, is wrapped in the sequences the style opens and closes
// a line with, each reset inside it opening the style again, and anything else is painted by Paint
func (in ink) paint(text string) string {
	if in.open == "" || strings.ContainsAny(text, "\n\r\t") {
		return Paint(in.style, text)
	}
	text = strings.ReplaceAll(text, "\x1b[0m", "\x1b[m")
	return in.open + strings.ReplaceAll(text, "\x1b[m", "\x1b[m"+in.open) + in.close
}

// Table at column widths laid out beforehand that paints each line on its own, in styles made once: a long table paints only its rows in
// view, and its columns, measured over every row, hold still as it scrolls
type Grid struct {
	cols   []Column
	widths []int
	width  int
	t      theme.Theme
	// Last column with room
	last int
	// Inks of the head and of each mark of a row
	head  ink
	inks  [4]ink
	rule  string
	field lipgloss.Style
	// Text of the cell typed into while the text the next key replaces shows selected
	chosen lipgloss.Style
}

// Grid of the columns at the widths Columns or Spread laid them out at, in a table width cells wide
func NewGrid(cols []Column, widths []int, width int, t theme.Theme) *Grid {
	g := &Grid{cols: cols, widths: widths, width: width, t: t}
	for i := range cols {
		if widths[i] > 0 {
			g.last = i
		}
	}
	gap := strings.Repeat(" ", tableGap)
	inked := func(st lipgloss.Style, gutter string) ink { return inkOf(st, gutter, gap) }
	head := lipgloss.NewStyle().Foreground(t.TextDim).Bold(true)
	body := lipgloss.NewStyle().Foreground(t.Text)
	sel := lipgloss.NewStyle().Foreground(t.On(t.Steel)).Background(t.Steel).Bold(true)
	mark := lipgloss.NewStyle().Foreground(t.Over(t.Steel, t.Ice)).Background(t.Steel).Bold(true)
	tinted := lipgloss.NewStyle().Foreground(t.Text).Background(t.Ghost)
	tick := lipgloss.NewStyle().Foreground(t.Ice).Background(t.Ghost).Bold(true)
	rest := strings.Repeat(" ", tableGutter-1)
	g.head = inked(head, head.Render(strings.Repeat(" ", tableGutter)))
	g.inks[Plain] = inked(body, body.Render(strings.Repeat(" ", tableGutter)))
	g.inks[Lit] = inked(sel, mark.Render(t.Glyphs.Cursor)+sel.Render(rest))
	g.inks[Held] = inked(body.Bold(true), lipgloss.NewStyle().Foreground(t.TextDim).Render(t.Glyphs.Cursor)+body.Render(rest))
	g.inks[Tinted] = inked(tinted, tick.Render(t.Glyphs.Marked)+tinted.Render(rest))
	g.rule = lipgloss.NewStyle().Foreground(t.Steel).Render(strings.Repeat(t.Glyphs.Rule, max(width, 0)))
	g.field = lipgloss.NewStyle().Foreground(t.Ice).Background(t.Bg).Bold(true)
	g.chosen = lipgloss.NewStyle().Foreground(t.Bg).Background(t.Ice).Bold(true)
	return g
}

// Lines above the rows: the titles and the rule under them, none when no column has a title
func (g *Grid) Titles() []string {
	if len(g.cols) == 0 || g.width <= 0 || Head(g.cols) == 0 {
		return nil
	}
	titles := make([]string, len(g.cols))
	for i, c := range g.cols {
		titles[i] = lang.Upper(c.Title)
	}
	return []string{g.line(titles, g.head, nil), g.rule}
}

// Line of a row painted as marked, the cell the edit names shown as it is being typed into on the lit row
func (g *Grid) Row(cells []string, mark Mark, edit *Edit) string {
	if len(g.cols) == 0 || g.width <= 0 {
		return ""
	}
	if mark != Lit {
		return g.line(cells, g.inks[min(max(mark, Plain), Tinted)], nil)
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
	sb.WriteString(in.gutter)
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
