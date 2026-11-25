// Package markup writes the Markdown of the agent's replies the way each chat app shows text: its own marks for bold, code and links where
// it has them, and plain words where it has none
package markup

import (
	"html"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// How one chat app writes what Markdown marks. A nil function leaves what it would mark as its text alone
type Dialect struct {
	// Makes plain text safe to stand among the app's marks
	Escape func(text string) string
	// Each takes what is inside, already written the app's way
	Bold, Italic, Strike func(inner string) string
	// Text hidden until a person shows it, written between two pairs of bars; the bars kept as they are when nil, for an app that reads
	// them itself or has no such text
	Spoiler func(inner string) string
	// Code within a line, and a block of it with the language its fence named; both take the code as it was written
	Code func(code string) string
	Pre  func(language, code string) string
	// A link, its text already written the app's way
	Link func(text, address string) string
	// A heading of the level, and lines quoted from someone
	Heading func(level int, text string) string
	Quote   func(text string) string
	// What starts an item of a list with no numbers, a dash and a space when empty
	Bullet string
	// What a line that only divides is written as, three dashes when empty
	Rule string
	// The app draws tables itself, so one is left as it was written rather than set in a block of code
	Tables bool
	// A line of small type, written in Markdown as a line that starts with -#, as Discord shows it, such as the model's thinking above an
	// answer; the line as the rest of the text when nil, so no app shows the -#
	Small func(text string) string
	// The app reads Markdown itself: each line goes on exactly as it was written, its escapes and marks left to the app, but for what the
	// dialect has a way of its own for: a heading where Heading is set, lines quoted where Quote is, an item of a list where Bullet is, a
	// dividing line where Rule is, a block of code where Pre is, a table where Tables is not, and a line of small type
	Markdown bool
}

// The Markdown as it was written, for an app that shows Markdown itself
func Same(markdown string) string { return markdown }

var (
	fenceLine   = regexp.MustCompile("^\\s{0,3}(```+|~~~+)\\s*([^`\\s]*)[^`]*$")
	headingLine = regexp.MustCompile(`^\s{0,3}(#{1,6})\s+(.*?)\s*#*\s*$`)
	bulletLine  = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	ruleLine    = regexp.MustCompile(`^\s{0,3}([-*_])(\s*[-*_]){2,}\s*$`)
	tableRule   = regexp.MustCompile(`^\s*\|?\s*:?-{1,}:?\s*(\|\s*:?-{1,}:?\s*)*\|?\s*$`)
	smallLine   = regexp.MustCompile(`^-#(?:\s+(.*))?$`)
)

// Writes the Markdown the way the dialect's app shows it, line by line: blocks of code, headings, quotes, tables and the items of lists
// each in the app's own way, and within a line bold, italic, struck text, code and links. An app that reads Markdown itself gets it as
// it was written, but for what its dialect has a way of its own for
func Render(markdown string, d Dialect) string {
	if d.Markdown {
		return d.markdown(markdown)
	}
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if open := fenceLine.FindStringSubmatch(line); open != nil {
			// A block whose fence is never closed runs to the end, as the apps that show Markdown take it
			var code []string
			for i++; i < len(lines); i++ {
				if end := fenceLine.FindStringSubmatch(lines[i]); end != nil && strings.HasPrefix(end[1], open[1][:1]) && len(end[1]) >= len(open[1]) &&
					end[2] == "" {
					break
				}
				code = append(code, lines[i])
			}
			out = append(out, d.pre(open[2], strings.Join(code, "\n")))
			continue
		}
		if i+1 < len(lines) && strings.Contains(line, "|") && tableRule.MatchString(lines[i+1]) && strings.Contains(lines[i+1], "-") {
			rows := [][]string{cells(line)}
			end := i + 2
			for ; end < len(lines) && strings.Contains(lines[end], "|") && strings.TrimSpace(lines[end]) != ""; end++ {
				rows = append(rows, cells(lines[end]))
			}
			if d.Tables {
				out = append(out, lines[i:end]...)
			} else {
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
		switch heading, bullet, small := headingLine.FindStringSubmatch(line), bulletLine.FindStringSubmatch(line),
			smallLine.FindStringSubmatch(line); {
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
		case ruleLine.MatchString(line):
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

// The Markdown as an app that reads Markdown itself takes it: each line as it was written, but for what the dialect has a way of its
// own for. A block of code goes on as it was fenced, a fence never closed running to the end, unless the dialect writes blocks its own
// way, and nothing inside one is read as anything but code
func (d Dialect) markdown(markdown string) string {
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if open := fenceLine.FindStringSubmatch(line); open != nil {
			start := i
			var code []string
			for i++; i < len(lines); i++ {
				end := fenceLine.FindStringSubmatch(lines[i])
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
		if i+1 < len(lines) && strings.Contains(line, "|") && tableRule.MatchString(lines[i+1]) && strings.Contains(lines[i+1], "-") {
			end := i + 2
			for ; end < len(lines) && strings.Contains(lines[end], "|") && strings.TrimSpace(lines[end]) != ""; end++ {
			}
			if d.Tables {
				out = append(out, lines[i:end]...)
			} else {
				var rows [][]string
				for _, row := range append(lines[i:i+1:i+1], lines[i+2:end]...) {
					rows = append(rows, cells(row))
				}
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
		switch small, heading, bullet := smallLine.FindStringSubmatch(line), headingLine.FindStringSubmatch(line),
			bulletLine.FindStringSubmatch(line); {
		case small != nil && d.Small != nil:
			out = append(out, d.Small(small[1]))
		case small != nil:
			out = append(out, small[1])
		case heading != nil && d.Heading != nil:
			out = append(out, d.Heading(len(heading[1]), heading[2]))
		case ruleLine.MatchString(line):
			// A dividing line, which a dash that starts it would otherwise make an item of a list
			out = append(out, orElse(d.Rule, line))
		case bullet != nil && d.Bullet != "":
			out = append(out, bullet[1]+d.Bullet+bullet[2])
		default:
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// A block of code the app's way, as it was fenced when the app has no way of its own
func (d Dialect) pre(language, code string) string {
	if d.Pre != nil {
		return d.Pre(language, code)
	}
	return "```" + language + "\n" + code + "\n```"
}

// Plain text made safe for the app
func (d Dialect) escape(text string) string {
	if d.Escape != nil {
		return d.Escape(text)
	}
	return text
}

// Cells of one row of a table, the bars at its ends dropped
func cells(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimSuffix(strings.TrimPrefix(line, "|"), "|")
	parts := strings.Split(line, "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// A table as lines of text with its columns in line, a rule under its head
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

// Marks that pair up around text within a line, longest first, each with the dialect's way of writing what they hold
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

// What is both bold and italic, the app's way, as it was marked when the app marks neither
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

// One line the app's way: code, links and the marks that pair up around text, everything else made safe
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
					out.WriteString("`" + code + "`")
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
					out.WriteString("[" + shown + "](" + address + ")")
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
			// An address written bare is kept whole, so the marks inside it pair with nothing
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
			// An app with no way of its own for a mark is sent the mark as it was written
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

// The text between a mark at the place and the mark that closes it, with how much of the line both take. A mark opens only before
// something that is no space and closes only after something that is none, and an underscore inside a word marks nothing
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
		// A single mark right before another of its kind is the start of a longer one, not the end of this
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

// A link or a picture at the start of the text: its words, its address and how much of the line it takes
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
				// A title after the address is no part of it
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

// Markdown as text with no marks at all, for an app that shows text as it is: what was bold or italic as its words, a link as its words
// and its address, a heading as its line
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

// What a mark held, with the mark gone
func unmarked(inner string) string { return inner }

// A link as its words with its address after them, the address alone when the words say nothing more
func plainLink(text, address string) string {
	if text == "" || text == address {
		return address
	}
	return text + " (" + address + ")"
}

// Markdown as the HTML a chat app takes: the few tags Telegram and its like know, with every line end kept as it is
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

// Makes text safe among Slack's marks
var slackEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// Slack's own forms written in a reply, which Slack reads as they are: a person, a channel or a group called, everyone in a channel called,
// and an address with the words it shows
var slackEntity = regexp.MustCompile(`<(?:[@#!][^<>\s]+|(?:https?|mailto):[^<>\s]+)>`)

// Makes text safe among Slack's marks, Slack's own forms written in it left as they are
func slackSafe(text string) string {
	var b strings.Builder
	last := 0
	for _, at := range slackEntity.FindAllStringIndex(text, -1) {
		b.WriteString(slackEscape.Replace(text[last:at[0]]))
		b.WriteString(text[at[0]:at[1]])
		last = at[1]
	}
	b.WriteString(slackEscape.Replace(text[last:]))
	return b.String()
}

// Markdown as Slack's own marks, Slack's own forms such as a person called by their id kept as they are
var Slack = Dialect{
	Escape:  slackSafe,
	Bold:    func(inner string) string { return "*" + inner + "*" },
	Italic:  func(inner string) string { return "_" + inner + "_" },
	Strike:  func(inner string) string { return "~" + inner + "~" },
	Code:    func(code string) string { return "`" + slackEscape.Replace(code) + "`" },
	Pre:     func(_, code string) string { return "```\n" + slackEscape.Replace(code) + "\n```" },
	Link:    func(text, address string) string { return "<" + address + "|" + text + ">" },
	Heading: func(_ int, text string) string { return "*" + text + "*" },
	Quote:   func(text string) string { return "> " + strings.ReplaceAll(text, "\n", "\n> ") },
	Bullet:  "• ",
}

// Markdown as the marks WhatsApp, Signal's like and Google Chat share: stars for bold, underscores for italic, tildes for struck text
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

// Markdown for an app that shows Markdown itself but draws no tables: as it was written, each table set in a block of code and each
// line of small type as a plain line
var Tableless = Dialect{Markdown: true}

// Markdown for an app that shows Markdown itself, tables too: as it was written, each line of small type as a plain line
var Native = Dialect{Markdown: true, Tables: true}

// Markdown as Discord shows it: as it was written, each table set in a block of code, and a line of small type as Discord's own, after -#
var Discord = Dialect{Markdown: true, Small: func(text string) string {
	if text == "" {
		return ""
	}
	return "-# " + text
}}

// Characters of the text as an app that counts in UTF-16 units counts them, such as Telegram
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

// Bytes of the text, for an app whose limit counts those
func Bytes(text string) int { return len(text) }
