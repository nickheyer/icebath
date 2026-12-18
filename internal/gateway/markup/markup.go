// Package markup translates Markdown replies into chat-app-specific formatting or plain text.
package markup

import (
	"fmt"
	"html"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Dialect defines formatting hooks for a target chat app. Nil hooks leave text unformatted.
type Dialect struct {
	// Escape escapes plain text so it does not trigger formatting markup.
	Escape func(text string) string
	// Bold, Italic, and Strike wrap already-formatted inner text.
	Bold, Italic, Strike func(inner string) string
	// Spoiler formats ||spoiler|| spans; if nil, the bars are preserved verbatim.
	Spoiler func(inner string) string
	// Code and Pre format inline code and fenced code blocks using raw code text.
	Code func(code string) string
	Pre  func(language, code string) string
	// Link formats hyperlinks using already-formatted label text and a raw URL.
	Link func(text, address string) string
	// Heading and Quote format headings (1-6) and blockquotes.
	Heading func(level int, text string) string
	Quote   func(text string) string
	// Bullet prefixes unordered list items (defaults to "- ").
	Bullet string
	// Rule renders horizontal rules (defaults to "---").
	Rule string
	// Tables preserves Markdown pipe tables verbatim instead of converting them to preformatted grids.
	Tables bool
	// TableRows renders pipe tables as one bold heading per row with a bullet for each cell instead of a preformatted grid, which reads
	// better on a narrow chat screen. Tables takes precedence.
	TableRows bool
	// Small formats Discord-style -# subtext lines; if nil, lines render as normal text without the -# prefix.
	Small func(text string) string
	// Markdown preserves Markdown syntax verbatim except for block elements that have custom hooks or Tables=false.
	Markdown bool
}

// Same returns markdown unchanged.
func Same(markdown string) string { return markdown }

var (
	fenceLine   = lazyRegexp("^\\s{0,3}(```+|~~~+)\\s*([^`\\s]*)[^`]*$")
	headingLine = lazyRegexp(`^\s{0,3}(#{1,6})\s+(.*?)\s*#*\s*$`)
	bulletLine  = lazyRegexp(`^(\s*)[-*+]\s+(.*)$`)
	ruleLine    = lazyRegexp(`^\s{0,3}([-*_])(\s*[-*_]){2,}\s*$`)
	tableRule   = lazyRegexp(`^\s*\|?\s*:?-{1,}:?\s*(\|\s*:?-{1,}:?\s*)*\|?\s*$`)
	smallLine   = lazyRegexp(`^-#(?:\s+(.*))?$`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Render converts markdown according to d, handling block elements (code fences, tables, quotes, headings, rules, lists)
// and inline spans (code, links, bold, italic, strikethrough, spoilers).
func Render(markdown string, d Dialect) string {
	if d.Markdown {
		return d.markdown(markdown)
	}
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	var out []string
	fencePattern := fenceLine()
	headingPattern := headingLine()
	bulletPattern := bulletLine()
	rulePattern := ruleLine()
	tablePattern := tableRule()
	smallPattern := smallLine()
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if open := fencePattern.FindStringSubmatch(line); open != nil {
			// Unclosed fenced code blocks run to the end of the message, matching CommonMark behavior.
			var code []string
			for i++; i < len(lines); i++ {
				if end := fencePattern.FindStringSubmatch(lines[i]); end != nil && strings.HasPrefix(end[1], open[1][:1]) && len(end[1]) >= len(open[1]) &&
					end[2] == "" {
					break
				}
				code = append(code, lines[i])
			}
			out = append(out, d.pre(open[2], strings.Join(code, "\n")))
			continue
		}
		if i+1 < len(lines) && strings.Contains(line, "|") && tablePattern.MatchString(lines[i+1]) && strings.Contains(lines[i+1], "-") {
			rows := [][]string{cells(line)}
			end := i + 2
			for ; end < len(lines) && strings.Contains(lines[end], "|") && strings.TrimSpace(lines[end]) != ""; end++ {
				rows = append(rows, cells(lines[end]))
			}
			switch grouped := rowGroups(rows); {
			case d.Tables:
				out = append(out, lines[i:end]...)
			case d.TableRows && grouped != nil:
				for _, row := range grouped {
					out = append(out, d.inline(row))
				}
			default:
				out = append(out, d.pre("", grid(rows)))
			}
			i = end - 1
			continue
		}
		if strings.HasPrefix(strings.TrimLeft(line, " "), ">") {
			var quoted []string
			for ; i < len(lines) && strings.HasPrefix(strings.TrimLeft(lines[i], " "), ">"); i++ {
				quoted = append(quoted, d.inline(strings.TrimPrefix(strings.TrimPrefix(strings.TrimLeft(lines[i], " "), ">"), " ")))
			}
			i--
			text := strings.Join(quoted, "\n")
			if d.Quote != nil {
				text = d.Quote(text)
			} else {
				text = "> " + strings.ReplaceAll(text, "\n", "\n> ")
			}
			out = append(out, text)
			continue
		}
		switch heading, bullet, small := headingPattern.FindStringSubmatch(line), bulletPattern.FindStringSubmatch(line),
			smallPattern.FindStringSubmatch(line); {
		case small != nil:
			text := d.inline(small[1])
			if d.Small != nil {
				text = d.Small(text)
			}
			out = append(out, text)
		case heading != nil:
			text := d.inline(heading[2])
			if d.Heading != nil {
				text = d.Heading(len(heading[1]), text)
			} else {
				text = heading[1] + " " + text
			}
			out = append(out, text)
		case rulePattern.MatchString(line):
			out = append(out, orElse(d.Rule, "---"))
		case bullet != nil:
			out = append(out, bullet[1]+orElse(d.Bullet, "- ")+d.inline(bullet[2]))
		default:
			out = append(out, d.inline(line))
		}
	}
	return strings.Join(out, "\n")
}

func orElse(text, other string) string {
	if text == "" {
		return other
	}
	return text
}

// markdown applies block-level hooks while preserving native Markdown syntax.
func (d Dialect) markdown(markdown string) string {
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	var out []string
	fencePattern := fenceLine()
	headingPattern := headingLine()
	bulletPattern := bulletLine()
	rulePattern := ruleLine()
	tablePattern := tableRule()
	smallPattern := smallLine()
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if open := fencePattern.FindStringSubmatch(line); open != nil {
			start := i
			var code []string
			for i++; i < len(lines); i++ {
				end := fencePattern.FindStringSubmatch(lines[i])
				if end != nil && strings.HasPrefix(end[1], open[1][:1]) && len(end[1]) >= len(open[1]) && end[2] == "" {
					break
				}
				code = append(code, lines[i])
			}
			if d.Pre != nil {
				out = append(out, d.Pre(open[2], strings.Join(code, "\n")))
			} else {
				out = append(out, lines[start:min(i+1, len(lines))]...)
			}
			continue
		}
		if i+1 < len(lines) && strings.Contains(line, "|") && tablePattern.MatchString(lines[i+1]) && strings.Contains(lines[i+1], "-") {
			end := i + 2
			for ; end < len(lines) && strings.Contains(lines[end], "|") && strings.TrimSpace(lines[end]) != ""; end++ {
			}
			var rows [][]string
			for _, row := range append(lines[i:i+1:i+1], lines[i+2:end]...) {
				rows = append(rows, cells(row))
			}
			switch grouped := rowGroups(rows); {
			case d.Tables:
				out = append(out, lines[i:end]...)
			case d.TableRows && grouped != nil:
				out = append(out, grouped...)
			default:
				out = append(out, d.pre("", grid(rows)))
			}
			i = end - 1
			continue
		}
		if d.Quote != nil && strings.HasPrefix(strings.TrimLeft(line, " "), ">") {
			var quoted []string
			for ; i < len(lines) && strings.HasPrefix(strings.TrimLeft(lines[i], " "), ">"); i++ {
				quoted = append(quoted, strings.TrimPrefix(strings.TrimPrefix(strings.TrimLeft(lines[i], " "), ">"), " "))
			}
			i--
			out = append(out, d.Quote(strings.Join(quoted, "\n")))
			continue
		}
		switch small, heading, bullet := smallPattern.FindStringSubmatch(line), headingPattern.FindStringSubmatch(line),
			bulletPattern.FindStringSubmatch(line); {
		case small != nil && d.Small != nil:
			out = append(out, d.Small(small[1]))
		case small != nil:
			out = append(out, small[1])
		case heading != nil && d.Heading != nil:
			out = append(out, d.Heading(len(heading[1]), heading[2]))
		case rulePattern.MatchString(line):
			// Check horizontal rules before bullet lines so "---" is not treated as a list item.
			out = append(out, orElse(d.Rule, line))
		case bullet != nil && d.Bullet != "":
			out = append(out, bullet[1]+d.Bullet+bullet[2])
		default:
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// pre renders a code block using Pre, or a fenced block if Pre is nil.
func (d Dialect) pre(language, code string) string {
	if d.Pre != nil {
		return d.Pre(language, code)
	}
	return "```" + language + "\n" + code + "\n```"
}

// escape escapes plain text when Escape is set.
func (d Dialect) escape(text string) string {
	if d.Escape != nil {
		return d.Escape(text)
	}
	return text
}

// cells splits a pipe-delimited Markdown table row into trimmed cell values.
func cells(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	if strings.HasSuffix(line, "|") && !strings.HasSuffix(line, `\|`) {
		line = line[:len(line)-1]
	}
	// A pipe inside a code span or escaped with a backslash belongs to its cell.
	var parts []string
	var cell strings.Builder
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			if i+1 < len(line) && line[i+1] == '|' {
				cell.WriteString(`\|`)
				i++
				continue
			}
		case '`':
			run := len(line[i:]) - len(strings.TrimLeft(line[i:], "`"))
			fence := line[i : i+run]
			if end := strings.Index(line[i+run:], fence); end >= 0 {
				cell.WriteString(line[i : i+run+end+run])
				i += run + end + run - 1
				continue
			}
			cell.WriteString(fence)
			i += run - 1
			continue
		case '|':
			parts = append(parts, strings.TrimSpace(cell.String()))
			cell.Reset()
			continue
		}
		cell.WriteByte(line[i])
	}
	return append(parts, strings.TrimSpace(cell.String()))
}

// rowGroups renders table rows (headers first) as one bold heading per row with a bullet for each cell, the way a narrow chat screen
// reads a table. A first column the header row leaves out labels each row; otherwise the row's first filled cell is its heading and is
// not repeated as a bullet. A table with fewer than two columns or no data rows is returned as nil.
func rowGroups(rows [][]string) []string {
	if len(rows) < 2 || len(rows[0]) < 2 {
		return nil
	}
	headers := rows[0]
	labeled := len(rows[1]) == len(headers)+1
	var out []string
	for index, row := range rows[1:] {
		heading, data := "", row
		if labeled {
			if len(row) > 0 {
				heading, data = row[0], row[1:]
			}
		} else {
			for _, cell := range row {
				if cell != "" {
					heading = cell
					break
				}
			}
		}
		if heading == "" {
			heading = fmt.Sprintf("Row %d", index+1)
		}
		if len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, "**"+heading+"**")
		for i, header := range headers {
			value := ""
			if i < len(data) {
				value = data[i]
			}
			if labeled || value != heading {
				out = append(out, "• "+header+": "+value)
			}
		}
	}
	return out
}

// grid formats table rows as an aligned plain-text table with a dashed header separator.
func grid(rows [][]string) string {
	var widths []int
	for _, row := range rows {
		for i, cell := range row {
			if i >= len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], utf8.RuneCountInString(cell))
		}
	}
	var lines []string
	for n, row := range rows {
		var line []string
		for i, width := range widths {
			cell := ""
			if i < len(row) {
				cell = row[i]
			}
			line = append(line, cell+strings.Repeat(" ", width-utf8.RuneCountInString(cell)))
		}
		lines = append(lines, strings.TrimRight(strings.Join(line, "  "), " "))
		if n == 0 {
			var rule []string
			for _, width := range widths {
				rule = append(rule, strings.Repeat("-", max(width, 1)))
			}
			lines = append(lines, strings.Join(rule, "  "))
		}
	}
	return strings.Join(lines, "\n")
}

// marks returns inline delimiter pairs ordered longest-first.
func (d Dialect) marks() []struct {
	mark string
	wrap func(string) string
} {
	return []struct {
		mark string
		wrap func(string) string
	}{{"***", d.both}, {"___", d.both}, {"**", d.Bold}, {"__", d.Bold}, {"~~", d.Strike}, {"||", d.Spoiler}, {"*", d.Italic},
		{"_", d.Italic}}
}

// both formats combined bold and italic spans.
func (d Dialect) both(inner string) string {
	if d.Bold == nil && d.Italic == nil {
		return "***" + inner + "***"
	}
	if d.Italic != nil {
		inner = d.Italic(inner)
	}
	if d.Bold != nil {
		inner = d.Bold(inner)
	}
	return inner
}

// inline formats inline code, links, URLs, and emphasis spans within a line.
func (d Dialect) inline(text string) string {
	var out, plain strings.Builder
	flush := func() {
		if plain.Len() > 0 {
			out.WriteString(d.escape(plain.String()))
			plain.Reset()
		}
	}
	for i := 0; i < len(text); {
		rest := text[i:]
		switch {
		case rest[0] == '\\' && len(rest) > 1 && strings.ContainsRune("\\`*_{}[]()#+-.!~|<>", rune(rest[1])):
			plain.WriteByte(rest[1])
			i += 2
			continue
		case rest[0] == '`':
			run := len(rest) - len(strings.TrimLeft(rest, "`"))
			if end := strings.Index(rest[run:], rest[:run]); end > 0 {
				flush()
				code := strings.TrimSpace(rest[run : run+end])
				if d.Code != nil {
					out.WriteString(d.Code(code))
				} else {
					out.WriteByte('`')
					out.WriteString(code)
					out.WriteByte('`')
				}
				i += run + end + run
				continue
			}
		case rest[0] == '[' || strings.HasPrefix(rest, "!["):
			if label, address, size, ok := link(rest); ok {
				flush()
				shown := d.inline(label)
				if d.Link != nil {
					out.WriteString(d.Link(shown, address))
				} else {
					out.WriteByte('[')
					out.WriteString(shown)
					out.WriteString("](")
					out.WriteString(address)
					out.WriteByte(')')
				}
				i += size
				continue
			}
		case rest[0] == '<':
			if end := strings.IndexByte(rest, '>'); end > 0 && (strings.HasPrefix(rest[1:], "http://") || strings.HasPrefix(rest[1:], "https://")) &&
				!strings.ContainsAny(rest[1:end], " \n|") {
				flush()
				address := rest[1:end]
				if d.Link != nil {
					out.WriteString(d.Link(d.escape(address), address))
				} else {
					out.WriteString(address)
				}
				i += end + 1
				continue
			}
		case strings.HasPrefix(rest, "http://") || strings.HasPrefix(rest, "https://"):
			// Preserve bare URLs intact so underscores or asterisks inside them are not parsed as emphasis.
			end := strings.IndexFunc(rest, unicode.IsSpace)
			if end < 0 {
				end = len(rest)
			}
			plain.WriteString(rest[:end])
			i += end
			continue
		}
		matched := false
		for _, m := range d.marks() {
			if !strings.HasPrefix(rest, m.mark) {
				continue
			}
			inner, size, ok := paired(text, i, m.mark)
			if !ok {
				continue
			}
			flush()
			// Preserve original delimiters when the dialect provides no formatter for this span.
			shown := d.inline(inner)
			if m.wrap != nil {
				shown = m.wrap(shown)
			} else {
				shown = m.mark + shown + m.mark
			}
			out.WriteString(shown)
			i += size
			matched = true
			break
		}
		if matched {
			continue
		}
		_, width := utf8.DecodeRuneInString(rest)
		plain.WriteString(rest[:width])
		i += width
	}
	flush()
	return out.String()
}

// paired finds the matching closing delimiter for mark starting at at, enforcing whitespace and intraword underscore rules.
func paired(text string, at int, mark string) (inner string, size int, ok bool) {
	start := at + len(mark)
	if start >= len(text) || text[start] == ' ' || text[start] == '\t' || text[start] == mark[0] {
		return "", 0, false
	}
	if mark[0] == '_' && at > 0 {
		if before, _ := utf8.DecodeLastRuneInString(text[:at]); unicode.IsLetter(before) || unicode.IsDigit(before) {
			return "", 0, false
		}
	}
	for from := start; ; {
		end := strings.Index(text[from:], mark)
		if end < 0 {
			return "", 0, false
		}
		end += from
		after := end + len(mark)
		closes := end > start && text[end-1] != ' ' && text[end-1] != '\t' && text[end-1] != '\\'
		// Skip adjacent delimiter characters so single marks do not prematurely close longer runs.
		if closes && len(mark) == 1 && after < len(text) && text[after] == mark[0] {
			closes = false
			after++
		}
		if closes && mark[0] == '_' && after < len(text) {
			if next, _ := utf8.DecodeRuneInString(text[after:]); unicode.IsLetter(next) || unicode.IsDigit(next) {
				closes = false
			}
		}
		if closes {
			return text[start:end], after - at, true
		}
		from = after
		if from >= len(text) {
			return "", 0, false
		}
	}
}

// link parses a Markdown link or image at the start of text.
func link(text string) (label, address string, size int, ok bool) {
	start := 1
	if strings.HasPrefix(text, "!") {
		start = 2
	}
	depth := 1
	end := -1
	for i := start; i < len(text) && end < 0; i++ {
		switch text[i] {
		case '\\':
			i++
		case '[':
			depth++
		case ']':
			if depth--; depth == 0 {
				end = i
			}
		case '\n':
			return "", "", 0, false
		}
	}
	if end < 0 || end+1 >= len(text) || text[end+1] != '(' {
		return "", "", 0, false
	}
	depth = 1
	for i := end + 2; i < len(text); i++ {
		switch text[i] {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				address = strings.TrimSpace(text[end+2 : i])
				// Strip optional link title after the URL.
				if space := strings.IndexAny(address, " \t"); space > 0 {
					address = address[:space]
				}
				address = strings.Trim(address, "<>")
				if address == "" {
					return "", "", 0, false
				}
				return text[start:end], address, i + 1, true
			}
		case '\n':
			return "", "", 0, false
		}
	}
	return "", "", 0, false
}

// Plain strips formatting markup for plain-text chat apps.
var Plain = Dialect{
	Bold:    unmarked,
	Italic:  unmarked,
	Strike:  unmarked,
	Code:    func(code string) string { return code },
	Pre:     func(_, code string) string { return code },
	Link:    plainLink,
	Heading: func(_ int, text string) string { return text },
	Bullet:  "• ",
}

func unmarked(inner string) string { return inner }

func plainLink(text, address string) string {
	if text == "" || text == address {
		return address
	}
	return text + " (" + address + ")"
}

// HTML formats Markdown into the HTML subset supported by Telegram and similar apps.
var HTML = Dialect{
	Escape:  html.EscapeString,
	Bold:    func(inner string) string { return "<b>" + inner + "</b>" },
	Italic:  func(inner string) string { return "<i>" + inner + "</i>" },
	Strike:  func(inner string) string { return "<s>" + inner + "</s>" },
	Spoiler: func(inner string) string { return "<tg-spoiler>" + inner + "</tg-spoiler>" },
	Code:    func(code string) string { return "<code>" + html.EscapeString(code) + "</code>" },
	Pre: func(language, code string) string {
		if language != "" {
			return `<pre><code class="language-` + html.EscapeString(language) + `">` + html.EscapeString(code) + "</code></pre>"
		}
		return "<pre>" + html.EscapeString(code) + "</pre>"
	},
	Link: func(text, address string) string {
		return `<a href="` + html.EscapeString(address) + `">` + text + "</a>"
	},
	Heading: func(_ int, text string) string { return "<b>" + text + "</b>" },
	Quote:   func(text string) string { return "<blockquote>" + text + "</blockquote>" },
	Bullet:  "• ",
	Rule:    "———",
}

var slackEscape = sync.OnceValue(func() *strings.Replacer { return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;") })

// slackEntity matches Slack mrkdwn tokens (<@user>, <#channel>, <!here>, <url|label>) to keep unescaped.
var slackEntity = lazyRegexp(`<(?:[@#!][^<>\s]+|(?:https?|mailto):[^<>\s]+)>`)

// slackSafe escapes text for Slack mrkdwn while preserving Slack entity tags.
func slackSafe(text string) string {
	var b strings.Builder
	last := 0
	escaper := slackEscape()
	for _, at := range slackEntity().FindAllStringIndex(text, -1) {
		b.WriteString(escaper.Replace(text[last:at[0]]))
		b.WriteString(text[at[0]:at[1]])
		last = at[1]
	}
	b.WriteString(escaper.Replace(text[last:]))
	return b.String()
}

// Slack formats Markdown as Slack mrkdwn while preserving Slack entity mentions.
var Slack = Dialect{
	Escape:  slackSafe,
	Bold:    func(inner string) string { return "*" + inner + "*" },
	Italic:  func(inner string) string { return "_" + inner + "_" },
	Strike:  func(inner string) string { return "~" + inner + "~" },
	Code:    func(code string) string { return "`" + slackEscape().Replace(code) + "`" },
	Pre:     func(_, code string) string { return "```\n" + slackEscape().Replace(code) + "\n```" },
	Link:    func(text, address string) string { return "<" + address + "|" + text + ">" },
	Heading: func(_ int, text string) string { return "*" + text + "*" },
	Quote:   func(text string) string { return "> " + strings.ReplaceAll(text, "\n", "\n> ") },
	Bullet:  "• ",
}

// Stars formats Markdown for apps using *bold*, _italic_, and ~strike~ (WhatsApp, Signal, Google Chat).
var Stars = Dialect{
	Bold:    func(inner string) string { return "*" + inner + "*" },
	Italic:  func(inner string) string { return "_" + inner + "_" },
	Strike:  func(inner string) string { return "~" + inner + "~" },
	Code:    func(code string) string { return "`" + code + "`" },
	Pre:     func(_, code string) string { return "```\n" + code + "\n```" },
	Link:    plainLink,
	Heading: func(_ int, text string) string { return "*" + text + "*" },
	Bullet:  "• ",
}

// Tableless preserves Markdown except converting tables to code blocks and stripping -# subtext prefixes.
var Tableless = Dialect{Markdown: true}

// Native preserves Markdown and tables while stripping -# subtext prefixes.
var Native = Dialect{Markdown: true, Tables: true}

// Discord preserves Markdown, renders tables as a bold heading per row with a bullet per cell (Discord shows no tables), and keeps -#
// subtext lines.
var Discord = Dialect{Markdown: true, TableRows: true, Small: func(text string) string {
	if text == "" {
		return ""
	}
	return "-# " + text
}}

// UTF16 returns the length of text in UTF-16 code units (used by Telegram limits).
func UTF16(text string) int {
	n := 0
	for _, r := range text {
		if r >= 0x10000 {
			n++
		}
		n++
	}
	return n
}

// Bytes returns the byte length of text.
func Bytes(text string) int { return len(text) }
