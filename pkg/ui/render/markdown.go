// Package render has the text rendering that every card shares: markdown, code, diffs, tables and small formatters tuned to the theme.
package render

import (
	"bytes"
	"cmp"
	"fmt"
	"html"
	"image/color"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/ansi"
	"charm.land/glamour/v2/styles"
	"charm.land/lipgloss/v2"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/yuin/goldmark"
	gast "github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"

	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Markdown is a markdown renderer cached per theme and width. It lays out the tables in the markdown itself, and glamour renders the rest.
type Markdown struct {
	mu    sync.Mutex
	cache map[markdownAt]*glamour.TermRenderer
	// tables parses markdown the way glamour does, to find its tables. It is made the first time markdown has a table in it
	tables parser.Parser
}

// markdownAt is the theme and the width of a renderer's markdown.
type markdownAt struct {
	look  theme.ID
	width int
}

// NewMarkdown returns a markdown renderer with an empty cache.
func NewMarkdown() *Markdown { return &Markdown{cache: map[markdownAt]*glamour.TermRenderer{}} }

// hex returns a color's hex form, which glamour styles expect.
func hex(c color.Color) *string {
	if c == nil {
		return nil
	}
	r, g, b, _ := c.RGBA()
	s := fmt.Sprintf("#%02x%02x%02x", r>>8, g>>8, b>>8)
	return &s
}

// StyleConfig returns a glamour style made from the theme, starting from the dark, light or ASCII set.
func StyleConfig(t theme.Theme) ansi.StyleConfig {
	var cfg ansi.StyleConfig
	switch {
	case t.Plain:
		cfg = styles.ASCIIStyleConfig
	case isLight(t):
		cfg = styles.LightStyleConfig
	default:
		cfg = styles.DarkStyleConfig
	}
	zero := uint(0)
	cfg.Document.Margin = &zero
	cfg.Document.BlockPrefix = ""
	cfg.Document.BlockSuffix = ""
	// A nested list and a code block sit one nest step in, the step that nests every block a pane draws, in every look
	cfg.List.LevelIndent = space.Lead
	step := uint(space.Lead)
	cfg.CodeBlock.Margin = &step
	// Headings below the first level show by their weight and color, never by the source's hash marks. No heading has a background or an
	// underline, because a heading that wraps would end a filled box or a line at the edge of its text
	bold, italic := true, true
	for _, h := range []*ansi.StyleBlock{&cfg.H2, &cfg.H3, &cfg.H4, &cfg.H5, &cfg.H6} {
		h.Prefix = ""
		h.Bold = &bold
	}
	// A horizontal rule is the theme's rule, with a blank row above it and below it
	cfg.HorizontalRule.Format = "\n" + ruleText(t) + "\n"
	if t.Plain {
		return cfg
	}
	cfg.Document.Color = hex(t.Text)
	cfg.Text.Color = hex(t.Text)
	cfg.Heading.Color = hex(t.Text)
	cfg.H1.Prefix, cfg.H1.Suffix, cfg.H1.BackgroundColor = "", "", nil
	cfg.H1.Color = hex(t.Accent)
	cfg.H2.Color = hex(t.Ice)
	cfg.H3.Color = hex(t.Text)
	cfg.H4.Color = hex(t.Text)
	cfg.H4.Italic = &italic
	cfg.H5.Color = hex(t.TextDim)
	cfg.H6.Color = hex(t.TextDim)
	cfg.Link.Color = hex(t.Ice)
	cfg.LinkText.Color = hex(t.Ice)
	// Inline code shows in its color without a box, because code that wraps over two rows would end a box at the edge of its text
	cfg.Code.Prefix, cfg.Code.Suffix, cfg.Code.BackgroundColor = "", "", nil
	cfg.Code.Color = hex(t.Ice)
	cfg.BlockQuote.Color = hex(t.TextDim)
	cfg.Emph.Color = hex(t.Text)
	cfg.Strong.Color = hex(t.Text)
	cfg.Item.Color = hex(t.Text)
	cfg.Enumeration.Color = hex(t.Ice)
	cfg.HorizontalRule.Color = hex(t.Steel)
	// Code blocks take the chroma style that suits the theme, which glamour uses only without its own chroma colors
	cfg.CodeBlock.Theme = CodeStyle(t)
	cfg.CodeBlock.Chroma = nil
	return cfg
}

// ruleWidth is the number of the theme's rule marks in a markdown horizontal rule.
const ruleWidth = 8

// ruleText returns a markdown horizontal rule's marks in the theme, without their color.
func ruleText(t theme.Theme) string { return strings.Repeat(cmp.Or(t.Glyphs.Rule, "-"), ruleWidth) }

// isLight reports whether the theme has a light background.
func isLight(t theme.Theme) bool {
	if t.Bg == nil {
		return false
	}
	r, g, b, _ := t.Bg.RGBA()
	return (r>>8)+(g>>8)+(b>>8) > 3*128
}

// markdownKept is the number of width and theme pairs that a markdown renderer caches before it clears them all, because a window resized
// through many widths would grow the cache without end.
const markdownKept = 16

// markdownLeast is glamour's narrowest rendering width. Lines wraps a narrower pane's lines again at its own width.
const markdownLeast = 10

// Render returns the markdown's lines from Lines, joined into one string.
func (m *Markdown) Render(src string, width int, t theme.Theme) string {
	return strings.Join(m.Lines(src, width, t), "\n")
}

// glamoured renders markdown through glamour at width in the theme, without the blank lines around it, with each rule space.Gap rows apart
// from the text around it (see ruledApart), and returns the raw text's lines when glamour refuses the input. Each width's renderer is cached for the theme's identity, so a style loaded again under its name with
// other colors draws in the new colors.
func (m *Markdown) glamoured(src string, width int, t theme.Theme) []string {
	width = max(width, markdownLeast)
	key := markdownAt{look: t.ID(), width: width}
	r, ok := m.cache[key]
	if !ok {
		var err error
		r, err = glamour.NewTermRenderer(glamour.WithStyles(StyleConfig(t)), glamour.WithWordWrap(width), glamour.WithPreservedNewLines())
		if err != nil {
			return strings.Split(src, "\n")
		}
		if len(m.cache) >= markdownKept {
			clear(m.cache)
		}
		m.cache[key] = r
	}
	out, err := r.Render(src)
	if err != nil {
		return strings.Split(src, "\n")
	}
	return ruledApart(strings.Split(splitLinks(compact(strings.Trim(out, "\n"))), "\n"))
}

// linkEnd is the sequence that ends a hyperlink.
const linkEnd = "\x1b]8;;\x1b\\"

// splitLinks ends a hyperlink at the end of every line that it spans and opens it again before the next line's first word, so each line
// has complete links when lines show separately.
func splitLinks(out string) string {
	if !strings.Contains(out, "\x1b]8;") {
		return out
	}
	lines := strings.Split(out, "\n")
	open := ""
	for i, l := range lines {
		var b strings.Builder
		carried, live := open, false
		for at := 0; at < len(l); {
			n := sequenceLen(l[at:])
			switch seq := l[at : at+max(n, 1)]; {
			case n > 0 && strings.HasPrefix(seq, "\x1b]8;"):
				if open = seq; linkTarget(seq) == "" {
					open = ""
				}
				if open != "" || live {
					b.WriteString(seq)
				}
				carried, live = "", open != ""
			case n == 0 && seq != " " && carried != "":
				b.WriteString(carried + seq)
				carried, live = "", true
			default:
				b.WriteString(seq)
			}
			at += max(n, 1)
		}
		if live {
			b.WriteString(linkEnd)
		}
		lines[i] = b.String()
	}
	return strings.Join(lines, "\n")
}

// sequenceLen returns the byte length of the escape sequence at the string's start, and zero when the string starts with anything else.
func sequenceLen(s string) int {
	if len(s) < 2 || s[0] != '\x1b' {
		return 0
	}
	switch s[1] {
	case '[':
		for i := 2; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
		return len(s)
	case ']':
		for i := 2; i < len(s); i++ {
			if s[i] == '\a' {
				return i + 1
			}
			if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return len(s)
	}
	return 2
}

// linkTarget returns the address that a hyperlink sequence opens, and empty text when the sequence ends a link.
func linkTarget(seq string) string {
	body := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b]8;"), "\a"), "\x1b\\")
	_, target, _ := strings.Cut(body, ";")
	return target
}

// compact drops the padding that glamour puts after every line, and keeps spaces with a background color.
func compact(out string) string {
	lines := strings.Split(out, "\n")
	if strings.Contains(out, "\x1b[") && len(lines) > 1 {
		Carry(lines)
	}
	for i, l := range lines {
		if cut, ok := paddingStart(l); ok {
			lines[i] = l[:cut] + "\x1b[m"
		}
	}
	return strings.Join(lines, "\n")
}

// paddingStart returns where the trailing spaces and the style sequences that paint nothing start, and false when the line has no such
// spaces.
func paddingStart(l string) (int, bool) {
	end, spaces := len(l), 0
	for end > 0 && (l[end-1] == ' ' || l[end-1] == 'm') {
		if l[end-1] == ' ' {
			end--
			spaces++
			continue
		}
		start := strings.LastIndex(l[:end-1], "\x1b[")
		if start < 0 || strings.Trim(l[start+2:end-1], "0123456789;") != "" {
			return 0, false
		}
		end = start
	}
	if spaces == 0 {
		return 0, false
	}
	return max(end, lastPainted(l, end)), true
}

// lastPainted returns the offset after the last space at or after from under a background or reverse video, and zero when there is no
// such space.
func lastPainted(l string, from int) int {
	bg, last := false, 0
	for i := 0; i < len(l); {
		if strings.HasPrefix(l[i:], "\x1b[") {
			if j := strings.IndexByte(l[i:], 'm'); j > 0 && strings.Trim(l[i+2:i+j], "0123456789;") == "" {
				bg = background(bg, l[i+2:i+j])
				i += j + 1
				continue
			}
		}
		if i >= from && l[i] == ' ' && bg {
			last = i + 1
		}
		i++
	}
	return last
}

// background returns the background or reverse video state after a style sequence with the parameters applies to the state before it.
func background(bg bool, params string) bool {
	if params == "" {
		return false
	}
	parts := strings.Split(params, ";")
	for i := 0; i < len(parts); i++ {
		p := parts[i]
		switch {
		case p == "0" || p == "49" || p == "27":
			bg = false
		case p == "7" || p == "48" || len(p) == 2 && p[0] == '4' || len(p) == 3 && p[0] == '1' && p[1] == '0':
			bg = true
		}
		if p == "38" || p == "48" || p == "58" {
			if i+1 < len(parts) && parts[i+1] == "2" {
				i += 4
			} else {
				i += 2
			}
		}
	}
	return bg
}

// CodeStyle returns the chroma style name that suits the theme.
func CodeStyle(t theme.Theme) string {
	switch {
	case t.Plain:
		return "bw"
	case t.Name == "contrast":
		return "github-dark"
	case isLight(t):
		return "github"
	}
	return "catppuccin-mocha"
}

// Lines returns the markdown's lines at width in the theme, without the blank lines around them, except the space.Gap blank rows that set
// a horizontal rule at either end apart from whatever a card shows beside the lines. A tab in the source takes the columns up to its next
// stop, no line is wider than the width, so a pane's text never runs on past its last text column (see fitted), and a rule keeps
// space.Gap rows from the text around it (see ruledApart and layTable).
func (m *Markdown) Lines(src string, width int, t theme.Theme) []string {
	return ruleGaps(m.lines(src, width, t), t)
}

// lines returns the markdown's lines at width in the theme, without any blank line around them: each top-level table that layTable fits in
// the width laid out by it, a blank line apart from the blocks around it, and glamour's lines for the rest, where every other table shows
// as its rows' labeled values (see stacked).
func (m *Markdown) lines(src string, width int, t theme.Theme) []string {
	src = Untab(src)
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, block := range m.blocks(src, width, t) {
		out = joinBlocks(out, block)
	}
	return fitted(out, width)
}

// ruleGaps returns the lines with space.Gap blank rows before a horizontal rule on the first line and after one on the last line, so the
// rule keeps its gap from whatever a card shows beside the lines. A rule in color already has its blank rows, which hold the color's
// sequences and stay.
func ruleGaps(lines []string, t theme.Theme) []string {
	if len(lines) == 0 {
		return lines
	}
	rule := ruleText(t)
	if xansi.Strip(lines[0]) == rule {
		lines = append(make([]string, space.Gap), lines...)
	}
	if xansi.Strip(lines[len(lines)-1]) == rule {
		lines = append(slices.Clip(lines), make([]string, space.Gap)...)
	}
	return lines
}

// mdTable is a table in markdown source: the offsets where its lines start and end, whether it is a top-level block, the
// prefix that its container puts before its first line, such as a block quote's marks, its columns' alignments, and its cells.
type mdTable struct {
	from, to int
	top      bool
	prefix   string
	aligns   []mdAlign
	head     []gast.Node
	rows     [][]gast.Node
}

// blocks returns the markdown's blocks at width in the theme, each without blank lines around it: glamour's lines for the text between
// top-level tables, and each top-level table that fits laid out by layTable. A table inside a list or a quote, and a table too wide for
// its columns at their narrowest, shows as its rows' labeled values in glamour's lines instead. The text between tables keeps every link
// reference in the markdown, so a link still finds a reference that sits on the other side of a table.
func (m *Markdown) blocks(src string, width int, t theme.Theme) [][]string {
	if !strings.Contains(src, "|") {
		return [][]string{m.glamoured(src, width, t)}
	}
	if m.tables == nil {
		m.tables = goldmark.New(goldmark.WithExtensions(extension.GFM, extension.DefinitionList)).Parser()
	}
	source := []byte(src)
	pc := parser.NewContext()
	doc := m.tables.Parse(text.NewReader(source), parser.WithContext(pc))
	tables := tablesIn(doc, source)
	if len(tables) == 0 {
		return [][]string{m.glamoured(src, width, t)}
	}
	var refs strings.Builder
	for _, ref := range pc.References() {
		refs.WriteString("\n\n[" + string(ref.Label()) + "]: <" + string(ref.Destination()) + ">")
	}
	var out [][]string
	var chunk strings.Builder
	flush := func() {
		if strings.TrimSpace(chunk.String()) != "" {
			out = append(out, m.glamoured(chunk.String()+refs.String(), width, t))
		}
		chunk.Reset()
	}
	at := 0
	for _, tb := range tables {
		if tb.from < at {
			continue
		}
		chunk.Write(source[at:tb.from])
		at = tb.to
		if tb.top {
			head := make([]string, len(tb.head))
			for j, cell := range tb.head {
				head[j] = cellText(cell, source, t)
			}
			rows := make([][]string, len(tb.rows))
			for i, row := range tb.rows {
				rows[i] = make([]string, len(row))
				for j, cell := range row {
					rows[i][j] = cellText(cell, source, t)
				}
			}
			if lines, ok := layTable(tb.aligns, head, rows, width, t); ok {
				flush()
				out = append(out, lines)
				continue
			}
		}
		chunk.WriteString(stacked(tb, source))
	}
	chunk.Write(source[at:])
	flush()
	return out
}

// tablesIn returns the tables in a parsed document in their order in the source, with the lines each one spans: from its header's line to
// the end of its last row's line, or to its delimiter line's end when it has no rows.
func tablesIn(doc gast.Node, source []byte) []mdTable {
	var out []mdTable
	lineEnd := func(at int) int {
		if i := bytes.IndexByte(source[at:], '\n'); i >= 0 {
			return at + i + 1
		}
		return len(source)
	}
	_ = gast.Walk(doc, func(n gast.Node, entering bool) (gast.WalkStatus, error) {
		tb, ok := n.(*extast.Table)
		if !ok || !entering {
			return gast.WalkContinue, nil
		}
		first, last := tb.FirstChild(), tb.LastChild()
		if first == nil || first.Pos() < 0 || last.Pos() < 0 || first.Pos() > len(source) || last.Pos() > len(source) {
			return gast.WalkSkipChildren, nil
		}
		found := mdTable{top: tb.Parent() == doc}
		for _, a := range tb.Alignments {
			switch a {
			case extast.AlignRight:
				found.aligns = append(found.aligns, mdRight)
			case extast.AlignCenter:
				found.aligns = append(found.aligns, mdCenter)
			default:
				found.aligns = append(found.aligns, mdLeft)
			}
		}
		for r := first; r != nil; r = r.NextSibling() {
			var cells []gast.Node
			for c := r.FirstChild(); c != nil; c = c.NextSibling() {
				cells = append(cells, c)
			}
			if _, head := r.(*extast.TableHeader); head {
				found.head = cells
			} else {
				found.rows = append(found.rows, cells)
			}
		}
		start := bytes.LastIndexByte(source[:first.Pos()], '\n') + 1
		end := max(lineEnd(last.Pos()), lineEnd(min(lineEnd(first.Pos()), len(source))))
		found.from, found.to, found.prefix = start, end, string(source[start:first.Pos()])
		out = append(out, found)
		return gast.WalkSkipChildren, nil
	})
	return out
}

// stacked returns a table's markdown as its rows' labeled values, each row a paragraph with a line for each cell that has text, the
// column's header and a colon before the cell, and every line behind the table's container prefix. A table without rows shows its
// headers, one to a line. Blank lines set the paragraphs apart from each other and from the text around the table.
func stacked(tb mdTable, source []byte) string {
	blank := strings.TrimRight(tb.prefix, " ") + "\n"
	heads := make([]string, len(tb.head))
	for j, cell := range tb.head {
		heads[j] = cellSource(cell, source)
	}
	var b strings.Builder
	b.WriteString(blank)
	paragraph := func(lines []string) {
		for k, line := range lines {
			b.WriteString(tb.prefix + line)
			if k < len(lines)-1 {
				b.WriteString("  ")
			}
			b.WriteString("\n")
		}
		b.WriteString(blank)
	}
	if len(tb.rows) == 0 {
		var lines []string
		for _, head := range heads {
			if head != "" {
				lines = append(lines, safeLead(head))
			}
		}
		paragraph(lines)
	}
	for _, row := range tb.rows {
		var lines []string
		for j, cell := range row {
			value := cellSource(cell, source)
			switch {
			case value == "":
				continue
			case j < len(heads) && heads[j] != "":
				value = heads[j] + ": " + value
			default:
				value = safeLead(value)
			}
			lines = append(lines, value)
		}
		if len(lines) > 0 {
			paragraph(lines)
		}
	}
	return b.String()
}

// cellSource returns a table cell's markdown as written, trimmed.
func cellSource(cell gast.Node, source []byte) string {
	var b strings.Builder
	lines := cell.Lines()
	for i := range lines.Len() {
		seg := lines.At(i)
		b.Write(seg.Value(source))
	}
	return strings.TrimSpace(b.String())
}

// listLead matches the digits and the mark that start a numbered list item.
var listLead = regexp.MustCompile(`^([0-9]+)([.)])`)

// safeLead returns markdown that starts a line as text: a leading punctuation mark that could open a heading, a quote, a list, code or a
// rule is escaped, and so is the mark after the digits of a numbered list item.
func safeLead(s string) string {
	if s == "" {
		return s
	}
	if c := s[0]; c < 0x80 && strings.IndexByte("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", c) >= 0 {
		return "\\" + s
	}
	return listLead.ReplaceAllString(s, "$1\\$2")
}

// brTag matches an HTML line break, which a table cell uses to start a new line.
var brTag = regexp.MustCompile(`(?i)^<br\s*/?>$`)

// cellText returns a table cell's inline markdown as styled text, the way glamour styles the same markdown in a paragraph: emphasis, code,
// struck text, links and images, in the text color. A line break that the cell asks for with <br> starts a new line in the cell, and other
// raw HTML shows nothing, like in glamour's output.
func cellText(cell gast.Node, source []byte, t theme.Theme) string {
	said := inlineText(cell, source, t)
	if t.Plain {
		return said
	}
	return Paint(lipgloss.NewStyle().Foreground(t.Text), said)
}

// inlineText returns the styled text of a node's inline children.
func inlineText(n gast.Node, source []byte, t theme.Theme) string {
	var b strings.Builder
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		b.WriteString(inlineOf(c, source, t))
	}
	return b.String()
}

// inlineOf returns one inline node's styled text.
func inlineOf(n gast.Node, source []byte, t theme.Theme) string {
	switch n := n.(type) {
	case *gast.Text:
		said := unescaped(string(n.Segment.Value(source)))
		if n.SoftLineBreak() || n.HardLineBreak() {
			said += " "
		}
		return said
	case *gast.String:
		return unescaped(string(n.Value))
	case *gast.CodeSpan:
		var b strings.Builder
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			if part, ok := c.(*gast.Text); ok {
				b.Write(part.Segment.Value(source))
			}
		}
		code := html.UnescapeString(b.String())
		if t.Plain {
			return "`" + code + "`"
		}
		return tinted(code, t.Ice, false)
	case *gast.Emphasis:
		inner := inlineText(n, source, t)
		if t.Plain {
			mark := strings.Repeat("*", n.Level)
			return mark + inner + mark
		}
		if n.Level >= 2 {
			return Paint(lipgloss.NewStyle().Bold(true), inner)
		}
		return Paint(lipgloss.NewStyle().Italic(true), inner)
	case *extast.Strikethrough:
		inner := inlineText(n, source, t)
		if t.Plain {
			return "~~" + inner + "~~"
		}
		return Paint(lipgloss.NewStyle().Strikethrough(true), inner)
	case *gast.Link:
		inner := inlineText(n, source, t)
		if !t.Plain {
			inner = Paint(lipgloss.NewStyle().Foreground(t.Ice), inner)
		}
		return xansi.SetHyperlink(string(n.Destination)) + inner + xansi.ResetHyperlink()
	case *gast.AutoLink:
		label := string(n.Label(source))
		if !t.Plain {
			label = tinted(label, t.Ice, false)
		}
		return xansi.SetHyperlink(string(n.URL(source))) + label + xansi.ResetHyperlink()
	case *gast.Image:
		return Dim(inlineText(n, source, t), t)
	case *gast.RawHTML:
		var b strings.Builder
		for i := range n.Segments.Len() {
			seg := n.Segments.At(i)
			b.Write(seg.Value(source))
		}
		if brTag.MatchString(strings.TrimSpace(b.String())) {
			return "\n"
		}
		return ""
	}
	return inlineText(n, source, t)
}

// unescaped returns markdown text with its backslash escapes and HTML entities resolved, the way glamour shows text.
func unescaped(s string) string {
	if strings.IndexByte(s, '\\') >= 0 {
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			if s[i] == '\\' && i+1 < len(s) && s[i+1] < 0x80 && strings.IndexByte("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", s[i+1]) >= 0 {
				i++
			}
			b.WriteByte(s[i])
		}
		s = b.String()
	}
	return html.UnescapeString(s)
}

// ruledApart returns glamour's lines with space.Gap blank lines between a rule, such as a horizontal rule, and the text right above and
// under it. Glamour never draws a table's rules, because Markdown lays out every table itself (see blocks).
func ruledApart(lines []string) []string {
	blank := func(line string) bool { return strings.TrimSpace(xansi.Strip(line)) == "" }
	var out []string
	for i, line := range lines {
		if !ruleLine(xansi.Strip(line)) {
			if out != nil {
				out = append(out, line)
			}
			continue
		}
		if out == nil {
			out = append(make([]string, 0, len(lines)+2*space.Gap), lines[:i]...)
		}
		if len(out) > 0 && !blank(out[len(out)-1]) {
			out = append(out, make([]string, space.Gap)...)
		}
		out = append(out, line)
		if i+1 < len(lines) && !blank(lines[i+1]) {
			out = append(out, make([]string, space.Gap)...)
		}
	}
	if out == nil {
		return lines
	}
	return out
}

// ruleLine reports whether a plain line is a rule that starts at the first column: at least ruleLeast rule cells and column crossings. A
// code block's lines start past its margin, so a code line never counts as a rule.
func ruleLine(plain string) bool {
	plain = strings.TrimRight(plain, " ")
	if utf8.RuneCountInString(plain) < ruleLeast || !strings.HasPrefix(plain, "─") && !strings.HasPrefix(plain, "-") {
		return false
	}
	return strings.IndexFunc(plain, func(r rune) bool { return !strings.ContainsRune("─-┼+|", r) }) < 0
}

// ruleLeast is the fewest cells a line of rule cells has to be taken for a rule.
const ruleLeast = 3

// fitted returns the lines with each line wider than width wrapped again at width. Glamour leaves the lines of a code block as long as the
// code has them, and renders nothing narrower than markdownLeast. Each part after a line's first starts with the line's lead, its run of
// blanks and quote bars, while the width holds the lead and a column of text, and at the first column otherwise.
func fitted(lines []string, width int) []string {
	if width <= 0 {
		return lines
	}
	var out []string
	for i, line := range lines {
		if xansi.StringWidth(line) <= width {
			if out != nil {
				out = append(out, line)
			}
			continue
		}
		if out == nil {
			out = append(make([]string, 0, len(lines)+1), lines[:i]...)
		}
		lead := leadWidth(xansi.Strip(line))
		if width-lead < 1 {
			lead = 0
		}
		// The line splits at its lead, which repeats before every wrapped part, carrying open styles from head into the tail so text is
		// never cut or dropped back to default color.
		head := xansi.Truncate(line, lead, "")
		var st sgrState
		if strings.Contains(head, "\x1b[") {
			st.feed(head)
			head += "\x1b[m"
		}
		tail := xansi.TruncateLeft(line, lead, "")
		if active := st.seq(); active != "" {
			tail = active + tail
		}
		for _, part := range strings.Split(Wrap(tail, width-lead), "\n") {
			out = append(out, head+part)
		}
	}
	if out == nil {
		return lines
	}
	return out
}

// leadWidth returns a plain line's lead width: the blanks and the quote bars before its text, each bar with the blank after it.
func leadWidth(plain string) int {
	n, bar := 0, false
	for _, r := range plain {
		switch {
		case r == ' ':
			bar = false
		case (r == '│' || r == '|') && !bar:
			bar = true
		default:
			if bar {
				return n - 1
			}
			return n
		}
		n++
	}
	return 0
}

// Stream renders the markdown for a text that grows at its end, such as a streaming reply. Each run of blocks that no later text can change
// is rendered once and kept. Only the open block after them is rendered again as the text grows, so a long reply costs the same per word
// as a short one. The lines equal the full text rendered at once.
type Stream struct {
	width int
	look  theme.ID
	// source is the start of the text, rendered into the kept blocks, and kept has their lines
	source string
	kept   []string
	// at is the text of the last request, and lines has its lines
	at    string
	lines []string
}

// Lines returns the text's lines at width in the theme. When the text is the last text with more after it, only the open block renders
// again. Any other text, width or theme starts over.
func (s *Stream) Lines(m *Markdown, text string, width int, t theme.Theme) []string {
	if width != s.width || t.ID() != s.look || !strings.HasPrefix(text, s.source) {
		*s = Stream{width: width, look: t.ID()}
	}
	if s.lines != nil && text == s.at {
		return s.lines
	}
	done := len(s.source)
	if end := settled(text, done); end > done {
		// Only blank lines before the first block render to nothing
		if chunk := text[done:end]; strings.TrimSpace(chunk) != "" {
			s.kept = joinBlocks(s.kept, m.lines(chunk, width, t))
		}
		s.source, done = text[:end], end
	}
	s.at, s.lines = text, ruleGaps(joinBlocks(slices.Clip(s.kept), m.lines(text[done:], width, t)), t)
	return s.lines
}

// Reset forgets the rendered lines, such as for a text that was removed with its session.
func (s *Stream) Reset() { *s = Stream{} }

// joinBlocks returns the lines of two runs of blocks with a blank line between them, like markdown between blocks.
func joinBlocks(before, after []string) []string {
	switch {
	case len(before) == 0:
		return after
	case len(after) == 0:
		return before
	}
	return append(append(before, ""), after...)
}

// settled returns the offset, at or after from, where the text's last block that a later line can still change starts: the start of the
// last line after a blank line that opens a paragraph or a heading, outside fenced code and raw HTML, because such a line ends every block
// before it. It returns from, which starts a line outside them, when no line does.
func settled(text string, from int) int {
	at, fence, raw, blank := from, "", "", false
	for i := from; i < len(text); {
		end := strings.IndexByte(text[i:], '\n')
		whole := end >= 0
		if !whole {
			end = len(text) - i
		}
		line := text[i : i+end]
		switch {
		case fence != "":
			if whole && closesFence(line, fence) {
				fence = ""
			}
		case raw != "":
			if strings.Contains(strings.ToLower(line), raw) {
				raw = ""
			}
		default:
			if blank && opensBlock(line, whole) {
				at = i
			}
			if whole {
				if fence = fenceOf(line); fence == "" {
					raw = rawEnd(line)
				}
			}
		}
		if blank = strings.TrimSpace(line) == ""; !whole {
			break
		}
		i += end + 1
	}
	return at
}

// opensBlock reports whether a line that starts in its first column opens a paragraph or a heading: no list item, quote, table, raw HTML,
// fenced code, rule, reference or definition starts there. It returns false while the line is still too short to tell.
func opensBlock(line string, whole bool) bool {
	r, size := utf8.DecodeRuneInString(line)
	switch {
	case line == "" || r == utf8.RuneError && size <= 1:
		return false
	case r == '#':
		return strings.TrimLeft(line, "#") != "" || whole
	case r == '-' || r == '*' || r == '+' || r == '_':
		// A list item starts with its mark and a space, and a rule has only its marks
		rest := line[1:]
		return rest != "" && rest[0] != ' ' && rest[0] != '\t' && strings.Trim(line, string(r)+" \t") != ""
	case r == '`' || r == '~':
		// Three marks open fenced code. Fewer start code or struck text inside a paragraph
		marks := len(line) - len(strings.TrimLeft(line, string(r)))
		return marks < 3 && marks < len(line)
	case r >= '0' && r <= '9':
		// Digits, then a dot or a bracket and a space, start a numbered list item
		digits := len(line) - len(strings.TrimLeft(line, "0123456789"))
		rest := line[digits:]
		if rest == "" || digits <= 9 && (rest[0] == '.' || rest[0] == ')') && (len(rest) == 1 || rest[1] == ' ' || rest[1] == '\t') {
			return false
		}
		return true
	}
	return !strings.ContainsRune(" \t>|<[:", r)
}

// fenceOf returns the marks that open fenced code on the line, and empty text when the line does not open fenced code.
func fenceOf(line string) string {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || trimmed == "" || trimmed[0] != '`' && trimmed[0] != '~' {
		return ""
	}
	marks := trimmed[:len(trimmed)-len(strings.TrimLeft(trimmed, trimmed[:1]))]
	if len(marks) < 3 || marks[0] == '`' && strings.Contains(trimmed[len(marks):], "`") {
		return ""
	}
	return marks
}

// closesFence reports whether the line closes the fenced code that the marks opened.
func closesFence(line, marks string) bool {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 {
		return false
	}
	run := len(trimmed) - len(strings.TrimLeft(trimmed, marks[:1]))
	return run >= len(marks) && strings.TrimSpace(trimmed[run:]) == ""
}

// rawEnd returns the lower case text that ends the raw HTML that the line opens and leaves open, which a blank line does not end. It
// returns empty text when the line does not leave such raw HTML open.
func rawEnd(line string) string {
	trimmed := strings.ToLower(strings.TrimLeft(line, " "))
	if len(line)-len(trimmed) > 3 || !strings.HasPrefix(trimmed, "<") {
		return ""
	}
	for _, tag := range []string{"script", "pre", "style", "textarea"} {
		if rest, ok := strings.CutPrefix(trimmed, "<"+tag); ok && (rest == "" || rest[0] == ' ' || rest[0] == '>' || rest[0] == '\t') {
			if end := "</" + tag + ">"; !strings.Contains(rest, end) {
				return end
			}
			return ""
		}
	}
	for _, pair := range [][2]string{{"<!--", "-->"}, {"<?", "?>"}, {"<![cdata[", "]]>"}} {
		if rest, ok := strings.CutPrefix(trimmed, pair[0]); ok {
			if !strings.Contains(rest, pair[1]) {
				return pair[1]
			}
			return ""
		}
	}
	if len(trimmed) > 2 && trimmed[1] == '!' && trimmed[2] >= 'a' && trimmed[2] <= 'z' && !strings.Contains(trimmed, ">") {
		return ">"
	}
	return ""
}
