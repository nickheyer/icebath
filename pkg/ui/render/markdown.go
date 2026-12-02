// Text rendering shared by every card, markdown, code, diffs, tables and small formatters tuned to the theme
package render

import (
	"fmt"
	"image/color"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/ansi"
	"charm.land/glamour/v2/styles"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Markdown renderer cached per theme and width
type Markdown struct {
	mu    sync.Mutex
	cache map[markdownAt]*glamour.TermRenderer
}

// Look and width a renderer draws markdown at
type markdownAt struct {
	look  theme.ID
	width int
}

func NewMarkdown() *Markdown { return &Markdown{cache: map[markdownAt]*glamour.TermRenderer{}} }

// Hex form of a color as glamour styles expect
func hex(c color.Color) *string {
	if c == nil {
		return nil
	}
	r, g, b, _ := c.RGBA()
	s := fmt.Sprintf("#%02x%02x%02x", r>>8, g>>8, b>>8)
	return &s
}

// Glamour style derived from the theme, starting from the dark, light or ASCII set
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
	// Headings below the first read by their weight and color, never by the hash marks of the source
	bold := true
	for _, h := range []*ansi.StyleBlock{&cfg.H2, &cfg.H3, &cfg.H4, &cfg.H5, &cfg.H6} {
		h.Prefix = ""
		h.Bold = &bold
	}
	underline := true
	cfg.H2.Underline = &underline
	if t.Plain {
		return cfg
	}
	cfg.Document.Color = hex(t.Text)
	cfg.Text.Color = hex(t.Text)
	cfg.Heading.Color = hex(t.Text)
	cfg.H1.Color = hex(t.Text)
	cfg.H1.BackgroundColor = hex(t.Steel)
	cfg.H2.Color = hex(t.Ice)
	cfg.H3.Color = hex(t.Ice)
	cfg.H4.Color = hex(t.Ice)
	cfg.H5.Color = hex(t.TextDim)
	cfg.H6.Color = hex(t.TextDim)
	cfg.Link.Color = hex(t.Ice)
	cfg.LinkText.Color = hex(t.Ice)
	cfg.Code.Color = hex(t.Ice)
	cfg.Code.BackgroundColor = hex(t.Surface)
	cfg.BlockQuote.Color = hex(t.TextDim)
	cfg.Emph.Color = hex(t.Text)
	cfg.Strong.Color = hex(t.Text)
	cfg.Item.Color = hex(t.Text)
	cfg.Enumeration.Color = hex(t.Ice)
	cfg.HorizontalRule.Color = hex(t.Steel)
	cfg.CodeBlock.Theme = CodeStyle(t)
	return cfg
}

// Reports whether the theme has a light background
func isLight(t theme.Theme) bool {
	if t.Bg == nil {
		return false
	}
	r, g, b, _ := t.Bg.RGBA()
	return (r>>8)+(g>>8)+(b>>8) > 3*128
}

// Widths and looks a markdown renderer keeps a renderer for before it lets go of them all, as a window resized through many widths would
// grow it without end
const markdownKept = 16

// Renders markdown at width in the theme, falling back to the raw text when glamour refuses the input. The renderer of each width is kept
// for the look of the theme, so a style handed in again under its own name with other colors draws in them
func (m *Markdown) Render(src string, width int, t theme.Theme) string {
	if width < 10 {
		width = 10
	}
	key := markdownAt{look: t.ID(), width: width}
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.cache[key]
	if !ok {
		var err error
		r, err = glamour.NewTermRenderer(glamour.WithStyles(StyleConfig(t)), glamour.WithWordWrap(width), glamour.WithPreservedNewLines())
		if err != nil {
			return src
		}
		if len(m.cache) >= markdownKept {
			clear(m.cache)
		}
		m.cache[key] = r
	}
	out, err := r.Render(src)
	if err != nil {
		return src
	}
	return splitLinks(compact(strings.TrimRight(out, "\n")))
}

// Sequence that ends a hyperlink
const linkEnd = "\x1b]8;;\x1b\\"

// Ends a hyperlink at the end of every line it runs over and opens it again before the first word of the next, so each line carries its links whole when lines are shown apart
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

// Bytes of the escape sequence a string starts with, zero when it starts with anything else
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

// Address a hyperlink sequence opens, empty for the one that ends a link
func linkTarget(seq string) string {
	body := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b]8;"), "\a"), "\x1b\\")
	_, target, _ := strings.Cut(body, ";")
	return target
}

// Drops the padding glamour puts after every line, keeping spaces that carry a background color
func compact(out string) string {
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		if cut, ok := paddingStart(l); ok {
			lines[i] = l[:cut] + "\x1b[m"
		}
	}
	return strings.Join(lines, "\n")
}

// Start of the trailing spaces and style sequences that paint nothing, false when a line has no such spaces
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

// Offset past the last space at or after from under a background or reverse video, zero when none is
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

// Background or reverse video state after a style sequence with the parameters is applied to the state before it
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

// Chroma style name that suits the theme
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

// Lines of markdown at width in the theme, without the blank lines around them
func (m *Markdown) Lines(src string, width int, t theme.Theme) []string {
	return strings.Split(strings.Trim(m.Render(src, width, t), "\n"), "\n")
}

// Markdown of a text that grows at its end, such as a reply as it streams in. Each run of blocks that no later text can change is rendered
// once and kept; only the block still open after them is rendered again as the text grows, so a long reply costs the same per word as a
// short one. The lines read as the whole text rendered at once does
type Stream struct {
	width int
	look  theme.ID
	// Start of the text the kept blocks were rendered from, and their lines
	source string
	kept   []string
	// Text the lines were last asked for, and those lines
	at    string
	lines []string
}

// Lines of the text at width in the theme, rendering again only the block still open once the text is the one asked for before with more
// after it; any other text, width or theme starts over
func (s *Stream) Lines(m *Markdown, text string, width int, t theme.Theme) []string {
	if width != s.width || t.ID() != s.look || !strings.HasPrefix(text, s.source) {
		*s = Stream{width: width, look: t.ID()}
	}
	if s.lines != nil && text == s.at {
		return s.lines
	}
	done := len(s.source)
	if end := settled(text, done); end > done {
		// Blank lines alone before the first block render to nothing
		if chunk := text[done:end]; strings.TrimSpace(chunk) != "" {
			s.kept = joinBlocks(s.kept, m.Lines(chunk, width, t))
		}
		s.source, done = text[:end], end
	}
	s.at, s.lines = text, joinBlocks(slices.Clip(s.kept), m.Lines(text[done:], width, t))
	return s.lines
}

// Forgets what was rendered, as for a text that went away with the session that wrote it
func (s *Stream) Reset() { *s = Stream{} }

// Lines of two runs of blocks, a blank line between them as markdown sets one between blocks
func joinBlocks(before, after []string) []string {
	switch {
	case len(before) == 0:
		return after
	case len(after) == 0:
		return before
	}
	return append(append(before, ""), after...)
}

// Offset, at or after from, where the last block of the text that a later line can still change starts: the start of the last line that a
// blank line comes before and that opens a paragraph or a heading, outside fenced code and raw HTML, as such a line ends every block before
// it. From itself, which is the start of a line outside them, when none does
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

// Whether a line in its first column opens a paragraph or a heading: no list item, quote, table, raw HTML, fenced code, rule, reference
// or definition starts there. False while too little of the line came to tell
func opensBlock(line string, whole bool) bool {
	r, size := utf8.DecodeRuneInString(line)
	switch {
	case line == "" || r == utf8.RuneError && size <= 1:
		return false
	case r == '#':
		return strings.TrimLeft(line, "#") != "" || whole
	case r == '-' || r == '*' || r == '+' || r == '_':
		// A list item starts with its mark and a space, a rule is its marks alone
		rest := line[1:]
		return rest != "" && rest[0] != ' ' && rest[0] != '\t' && strings.Trim(line, string(r)+" \t") != ""
	case r == '`' || r == '~':
		// Three marks open fenced code; fewer start code or struck text inside a paragraph
		marks := len(line) - len(strings.TrimLeft(line, string(r)))
		return marks < 3 && marks < len(line)
	case r >= '0' && r <= '9':
		// Digits then a dot or a bracket and a space start an item of a numbered list
		digits := len(line) - len(strings.TrimLeft(line, "0123456789"))
		rest := line[digits:]
		if rest == "" || digits <= 9 && (rest[0] == '.' || rest[0] == ')') && (len(rest) == 1 || rest[1] == ' ' || rest[1] == '\t') {
			return false
		}
		return true
	}
	return !strings.ContainsRune(" \t>|<[:", r)
}

// Marks that open fenced code on the line, empty when it opens none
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

// Whether the line closes fenced code the marks opened
func closesFence(line, marks string) bool {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 {
		return false
	}
	run := len(trimmed) - len(strings.TrimLeft(trimmed, marks[:1]))
	return run >= len(marks) && strings.TrimSpace(trimmed[run:]) == ""
}

// Raw HTML that a blank line does not end, by the text that does end it, lowercased: what the line opens and leaves open, empty for none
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
