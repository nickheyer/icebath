// Package render provides shared text, markdown, diff, table, and chart rendering tuned to the active theme.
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

	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Markdown caches glamour renderers by theme and width, and lays out top-level tables directly.
type Markdown struct {
	mu    sync.Mutex
	cache map[markdownAt]*glamour.TermRenderer
	// tables parses markdown to locate tables; initialized lazily on first table encounter.
	tables parser.Parser
}

// markdownAt keys cached glamour renderers by theme ID and render width.
type markdownAt struct {
	look  theme.ID
	width int
}

// NewMarkdown returns a Markdown renderer with an initialized cache.
func NewMarkdown() *Markdown { return &Markdown{cache: map[markdownAt]*glamour.TermRenderer{}} }

// hex formats a color as #rrggbb for glamour style configs.
func hex(c color.Color) *string {
	if c == nil {
		return nil
	}
	r, g, b, _ := c.RGBA()
	s := fmt.Sprintf("#%02x%02x%02x", r>>8, g>>8, b>>8)
	return &s
}

// StyleConfig builds a glamour StyleConfig from theme t.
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
	// Indent nested lists and code blocks by one standard lead step.
	cfg.List.LevelIndent = space.Lead
	step := uint(space.Lead)
	cfg.CodeBlock.Margin = &step
	// Distinguish subheadings by weight and color without hash prefixes, backgrounds, or underlines,
	// avoiding ragged boxes when headings wrap.
	bold, italic := true, true
	for _, h := range []*ansi.StyleBlock{&cfg.H2, &cfg.H3, &cfg.H4, &cfg.H5, &cfg.H6} {
		h.Prefix = ""
		h.Bold = &bold
	}
	// Render horizontal rules with one blank line above and below.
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
	// Omit background boxes on inline code so wrapped spans do not show ragged edges.
	cfg.Code.Prefix, cfg.Code.Suffix, cfg.Code.BackgroundColor = "", "", nil
	cfg.Code.Color = hex(t.Ice)
	cfg.BlockQuote.Color = hex(t.TextDim)
	cfg.Emph.Color = hex(t.Text)
	cfg.Strong.Color = hex(t.Text)
	cfg.Item.Color = hex(t.Text)
	cfg.Enumeration.Color = hex(t.Ice)
	cfg.HorizontalRule.Color = hex(t.Steel)
	// Use the matching chroma style unless the theme defines custom chroma colors.
	cfg.CodeBlock.Theme = CodeStyle(t)
	cfg.CodeBlock.Chroma = nil
	return cfg
}

// ruleWidth is the number of rule characters in a markdown horizontal rule.
const ruleWidth = 8

// ruleText returns the unstyled characters for a markdown horizontal rule.
func ruleText(t theme.Theme) string { return strings.Repeat(cmp.Or(t.Glyphs.Rule, "-"), ruleWidth) }

// isLight reports whether t has a light background color.
func isLight(t theme.Theme) bool {
	if t.Bg == nil {
		return false
	}
	r, g, b, _ := t.Bg.RGBA()
	return (r>>8)+(g>>8)+(b>>8) > 3*128
}

// markdownKept caps the number of cached glamour renderers before clearing on resize.
const markdownKept = 16

// markdownLeast is the minimum width passed to glamour; narrower outputs are re-wrapped in Lines.
const markdownLeast = 10

// Render formats markdown src into a single string wrapped at width.
func (m *Markdown) Render(src string, width int, t theme.Theme) string {
	return strings.Join(m.Lines(src, width, t), "\n")
}

// glamoured renders markdown via glamour at width, trims outer newlines, splits multiline hyperlinks,
// pads rules with space.Gap rows, and falls back to raw lines on error.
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

// linkEnd closes an OSC 8 hyperlink sequence.
const linkEnd = "\x1b]8;;\x1b\\"

// splitLinks terminates and reopens OSC 8 hyperlinks across line breaks so each line is self-contained.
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
				b.WriteString(carried)
				b.WriteString(seq)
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

// sequenceLen returns the byte length of the escape sequence at the start of s, or 0 if none.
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

// linkTarget extracts the URL from an OSC 8 sequence, or returns "" for a closing sequence.
func linkTarget(seq string) string {
	body := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b]8;"), "\a"), "\x1b\\")
	_, target, _ := strings.Cut(body, ";")
	return target
}

// compact strips trailing unstyled spaces added by glamour while preserving background-colored spaces.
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

// paddingStart returns the byte index where trailing unstyled spaces begin, or false if none exist.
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

// lastPainted returns the byte offset past the last space at or after from that has background or reverse-video styling.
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

// background returns whether background or reverse-video styling is active after applying SGR params.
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

// CodeStyle returns the chroma syntax-highlighting theme name for t.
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

// Lines renders markdown src into wrapped lines fitting within width cells,
// expanding tabs and preserving space.Gap padding around edge horizontal rules.
func (m *Markdown) Lines(src string, width int, t theme.Theme) []string {
	return ruleGaps(m.lines(src, width, t), t)
}

// lines renders markdown blocks at width, laying out fitting top-level tables directly
// and converting nested or overly wide tables into stacked key-value paragraphs.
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

// ruleGaps adds space.Gap blank rows before a leading horizontal rule and after a trailing one.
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

// mdTable describes a parsed markdown table's source span, nesting level, container prefix, alignments, and cells.
type mdTable struct {
	from, to int
	top      bool
	prefix   string
	aligns   []mdAlign
	head     []gast.Node
	rows     [][]gast.Node
}

// blocks splits markdown around tables, rendering text chunks with glamour (preserving all link
// reference definitions) and top-level fitting tables with layTable.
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
		refs.WriteString("\n\n[")
		refs.Write(ref.Label())
		refs.WriteString("]: <")
		refs.Write(ref.Destination())
		refs.WriteString(">")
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

// tablesIn walks doc and returns all tables in source order with their line-aligned byte spans.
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

// stacked formats a table as stacked paragraphs of "Header: Value" lines for nested or narrow tables,
// or header lines alone when the table has no body rows.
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
			b.WriteString(tb.prefix)
			b.WriteString(line)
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

// cellSource returns the trimmed raw markdown text of a table cell.
func cellSource(cell gast.Node, source []byte) string {
	var b strings.Builder
	lines := cell.Lines()
	for i := range lines.Len() {
		seg := lines.At(i)
		b.Write(seg.Value(source))
	}
	return strings.TrimSpace(b.String())
}

// listLead matches an ordered list item prefix such as "1." or "2)", compiled on first use.
var listLead = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^([0-9]+)([.)])`) })

// safeLead escapes leading markdown punctuation and ordered-list markers so text stays a plain paragraph.
func safeLead(s string) string {
	if s == "" {
		return s
	}
	if c := s[0]; c < 0x80 && strings.IndexByte("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", c) >= 0 {
		return "\\" + s
	}
	return listLead().ReplaceAllString(s, "$1\\$2")
}

// brTag matches an HTML <br> line break tag inside table cells, compiled on first use.
var brTag = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)^<br\s*/?>$`) })

// cellText renders a table cell's inline markdown (emphasis, code, strikethrough, links, images, and <br>) using theme t.
func cellText(cell gast.Node, source []byte, t theme.Theme) string {
	text := inlineText(cell, source, t)
	if t.Plain {
		return text
	}
	return Paint(lipgloss.NewStyle().Foreground(t.Text), text)
}

// inlineText renders all inline children of n.
func inlineText(n gast.Node, source []byte, t theme.Theme) string {
	var b strings.Builder
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		b.WriteString(inlineOf(c, source, t))
	}
	return b.String()
}

// inlineOf renders a single inline AST node.
func inlineOf(n gast.Node, source []byte, t theme.Theme) string {
	switch n := n.(type) {
	case *gast.Text:
		text := unescaped(string(n.Segment.Value(source)))
		if n.SoftLineBreak() || n.HardLineBreak() {
			text += " "
		}
		return text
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
		if brTag().MatchString(strings.TrimSpace(b.String())) {
			return "\n"
		}
		return ""
	}
	return inlineText(n, source, t)
}

// unescaped resolves backslash escapes and HTML entities in markdown text.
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

// ruledApart inserts space.Gap blank lines above and below horizontal rule lines.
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

// ruleLine reports whether plain starts at column 0 with at least ruleLeast rule characters.
func ruleLine(plain string) bool {
	plain = strings.TrimRight(plain, " ")
	if utf8.RuneCountInString(plain) < ruleLeast || !strings.HasPrefix(plain, "─") && !strings.HasPrefix(plain, "-") {
		return false
	}
	return strings.IndexFunc(plain, func(r rune) bool { return !strings.ContainsRune("─-", r) }) < 0
}

// ruleLeast is the minimum character count for a line to count as a horizontal rule.
const ruleLeast = 3

// fitted re-wraps any line wider than width cells, repeating leading spaces and quote bars on continuation lines
// and carrying active ANSI SGR styles across breaks.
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
		// Split at the lead prefix and repeat it on wrapped lines while propagating active SGR styles.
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

// leadWidth returns the width in runes of leading spaces and quote bars ("│" or "|") before text.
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

// Stream incrementally renders growing markdown text by caching completed blocks and only
// re-rendering the trailing open block, producing output identical to rendering the full text at once.
type Stream struct {
	width int
	look  theme.ID
	// source and kept hold the settled prefix text and its rendered lines.
	source string
	kept   []string
	// at and lines cache the most recent full input and rendered output.
	at    string
	lines []string
}

// Lines renders text at width for theme t, incrementally updating only the trailing open block
// when text extends the previously settled prefix.
func (s *Stream) Lines(m *Markdown, text string, width int, t theme.Theme) []string {
	if width != s.width || t.ID() != s.look || !strings.HasPrefix(text, s.source) {
		*s = Stream{width: width, look: t.ID()}
	}
	if s.lines != nil && text == s.at {
		return s.lines
	}
	done := len(s.source)
	if end := strs.Settled(text, done); end > done {
		// Skip leading whitespace-only chunks before the first block.
		if chunk := text[done:end]; strings.TrimSpace(chunk) != "" {
			s.kept = joinBlocks(s.kept, m.lines(chunk, width, t))
		}
		s.source, done = text[:end], end
	}
	s.at, s.lines = text, ruleGaps(joinBlocks(slices.Clip(s.kept), m.lines(text[done:], width, t)), t)
	return s.lines
}

// Reset clears the incremental render cache.
func (s *Stream) Reset() { *s = Stream{} }

// joinBlocks joins two rendered block slices with a single blank line between them.
func joinBlocks(before, after []string) []string {
	switch {
	case len(before) == 0:
		return after
	case len(after) == 0:
		return before
	}
	return append(append(before, ""), after...)
}
