package gateway

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/slack-go/slack"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	slackconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most a message shows of blocks, of the text of a section and of a heading, of the Markdown of a block of Markdown, and of the rows,
// columns and characters of a table
const (
	mostBlocks    = 50
	sectionLimit  = 3000
	headingLimit  = 150
	markdownLimit = 11500
	tableRows     = 100
	tableColumns  = 20
	tableChars    = 10000
)

// Refusals of Slack that say it took no such blocks, after which the reply goes in Slack's own marks
var rejections = []string{"invalid_blocks", "msg_too_long", "too_many_blocks"}

// Whether Slack refused the blocks of a message
func rejected(err error) bool {
	if refused, ok := errors.AsType[slack.SlackErrorResponse](err); ok {
		for _, word := range rejections {
			if strings.Contains(refused.Err, word) {
				return true
			}
		}
	}
	return false
}

// A block as the JSON Slack takes it, for blocks laid out from Markdown, which hold rich text Slack's library has no shape of its own for
type laid map[string]any

func (l laid) BlockType() slack.MessageBlockType { return slack.MessageBlockType(str(l["type"])) }

func (l laid) ID() string { return str(l["block_id"]) }

// Shows a whole reply in the place of what showed it being written, which Slack streamed or the app posted, and otherwise the way the
// profile has replies laid out: in blocks icebath lays out or as Markdown Slack lays out itself, in the place of the message named where
// one is. A reply in Slack's own marks goes the usual way, as does the answer to a slash command, which goes to one person alone
func (a *app) Rich(ctx context.Context, place gateway.Chat, into, markdown string, out gateway.Outgoing) (gateway.Sent, bool, error) {
	if out.Private {
		return gateway.Sent{}, false, nil
	}
	// Something told beside the reply, such as what a command did, and the lines of its tool progress go on their own and leave what shows
	// the reply as it is
	if f := a.flowOf(place); into == "" && f != nil && (out.Role == gateway.Answer || out.Role == gateway.Interim) {
		a.keep(place, nil)
		return a.commit(ctx, place, f, markdown, out)
	}
	shown := called(markdown, out.Mentions)
	set := a.laidOut(shown)
	if set == nil {
		return gateway.Sent{}, false, nil
	}
	text := strs.Fit(markup.Render(shown, markup.Slack), messageLimit, "…")
	if into != "" {
		_, _, _, err := a.at(place).api.UpdateMessageContext(ctx, place.ID, into, slack.MsgOptionText(text, false), slack.MsgOptionBlocks(set...))
		if err != nil {
			return unshown(err)
		}
		return gateway.Sent{IDs: []string{into}}, true, nil
	}
	var ts string
	err := a.through(place, func(w workspace) error {
		var err error
		_, ts, err = w.api.PostMessageContext(ctx, place.ID, append(a.posting(place, true), slack.MsgOptionText(text, false),
			slack.MsgOptionBlocks(set...))...)
		return err
	})
	if err != nil {
		return unshown(err)
	}
	return gateway.Sent{IDs: []string{ts}}, true, nil
}

// What a failure to show a reply in blocks says to the host. Blocks Slack refused leave the reply to go the usual way at once, as does
// any other refusal of Slack, which shows nothing of it. Any other failure may have come after Slack showed the reply, so the host posts
// it whole later rather than twice now
func unshown(err error) (gateway.Sent, bool, error) {
	if rejected(err) {
		return gateway.Sent{}, false, nil
	}
	_, refused := errors.AsType[slack.SlackErrorResponse](err)
	_, limited := errors.AsType[*slack.RateLimitedError](err)
	if refused || limited {
		return gateway.Sent{}, false, settled(err)
	}
	return gateway.Sent{}, true, err
}

// Puts the reply whole in the place of what showed it being written: what it grew by is added to the message Slack streams it into,
// whose stream then ends, or the message the app changed as it grew takes the reply's text. A reply that is more than what was streamed,
// such as one with the model's thinking or a footer about it, takes the place of what was streamed in that message once its stream ended.
// A reply laid out in blocks, or that calls people by name, takes that form in the message once it is whole. A reply the message can't
// hold, or that is not what was shown and was streamed into several messages, goes the usual way in their place
func (a *app) commit(ctx context.Context, place gateway.Chat, f *flow, markdown string, out gateway.Outgoing) (gateway.Sent, bool, error) {
	w := a.at(place)
	fits := utf8.RuneCountInString(markup.Render(called(markdown, out.Mentions), markup.Slack)) <= messageLimit
	// What the last message holds: the part of the reply streamed into it, or the whole reply for a message the app changed and for one
	// the reply is not the end of what was streamed
	held, streamed := markdown, false
	switch {
	case f.native && strings.HasPrefix(markdown, f.sent) && utf8.RuneCountInString(markdown[f.base:]) <= messageLimit:
		if err := a.grow(ctx, w, place, f, markdown); err != nil {
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("The end of a reply could not be streamed into its message of Slack")
			a.gone(ctx, w, place, f)
			return gateway.Sent{}, false, nil
		}
		if err := a.end(ctx, w, place, f); err != nil {
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("A stream of Slack could not be ended")
		}
		held, streamed = markdown[f.base:], true
	case f.native && len(f.before) == 0 && fits:
		if err := a.end(ctx, w, place, f); err != nil {
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("A stream of Slack could not be ended")
		}
	case !f.native && fits:
	default:
		a.gone(ctx, w, place, f)
		return gateway.Sent{}, false, nil
	}
	ids := append(slices.Clone(f.before), f.ts)
	shown := called(held, out.Mentions)
	set := a.laidOut(shown)
	// A streamed reply laid out in Slack's own marks that calls nobody by name is in its last form once its stream ended
	if streamed && set == nil && shown == held {
		return gateway.Sent{IDs: ids}, true, nil
	}
	text := strs.Fit(markup.Render(shown, markup.Slack), messageLimit, "…")
	_, _, _, err := w.api.UpdateMessageContext(ctx, place.ID, f.ts, slack.MsgOptionText(text, false), slack.MsgOptionBlocks(set...))
	if err != nil && set != nil && rejected(err) {
		_, _, _, err = w.api.UpdateMessageContext(ctx, place.ID, f.ts, slack.MsgOptionText(text, false), slack.MsgOptionBlocks())
	}
	if err != nil {
		if streamed {
			// The reply shows in the message as it was streamed, which holds it whole
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("A streamed reply of Slack could not take its last form")
			return gateway.Sent{IDs: ids}, true, nil
		}
		a.gone(ctx, w, place, f)
		return gateway.Sent{}, false, nil
	}
	return gateway.Sent{IDs: ids}, true, nil
}

// The Markdown of a reply as the blocks the profile has replies laid out in, with buttons under it for a thumb up or down where the
// profile asks for those; nil for a reply that goes in Slack's own marks, and for one too long for the blocks
func (a *app) laidOut(markdown string) []slack.Block {
	var blocks []slack.Block
	switch a.link.Config.GetString(slackconfig.Layout) {
	case slackconfig.LayoutMarkdown:
		// Slack lays out the Markdown as it is, but for what it has no way for, such as a line of small type, which goes as a plain line
		native := markup.Render(markdown, markup.Native)
		if strings.TrimSpace(native) == "" || utf8.RuneCountInString(native) > markdownLimit {
			return nil
		}
		blocks = []slack.Block{slack.NewMarkdownBlock("", native)}
	case slackconfig.LayoutBlocks:
		for _, block := range layout(markdown) {
			blocks = append(blocks, block)
		}
	}
	if blocks == nil {
		return nil
	}
	if a.link.Config.GetBool(slackconfig.Feedback) && len(blocks) < mostBlocks {
		label := func(text string) *slack.TextBlockObject {
			return slack.NewTextBlockObject(slack.PlainTextType, text, false, false)
		}
		blocks = append(blocks, slack.NewContextActionsBlock("feedback", slack.NewFeedbackButtonsBlockElement("feedback",
			slack.NewFeedbackButton(label("Good response"), "positive").WithAccessibilityLabel("Say that this response helped"),
			slack.NewFeedbackButton(label("Bad response"), "negative").WithAccessibilityLabel("Say that this response did not help"))))
	}
	return blocks
}

// Lines of Markdown that start something other than a paragraph
var (
	headingLine = regexp.MustCompile(`^\s{0,3}(#{1,6})\s+(.+?)\s*#*\s*$`)
	fenceLine   = regexp.MustCompile("^\\s*(`{3,}|~{3,})(.*)$")
	orderedLine = regexp.MustCompile(`^(\s*)(\d+)[.)]\s+(.*)$`)
	bulletLine  = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	quoteLine   = regexp.MustCompile(`^\s{0,3}>\s?(.*)$`)
	tableRule   = regexp.MustCompile(`^\s*\|?\s*:?-{1,}:?\s*(\|\s*:?-{1,}:?\s*)+\|?\s*$`)
)

// A line of small type, written in Markdown after -#, which Slack has no way for
var smallLine = regexp.MustCompile(`^\s*-#(?:\s+(.*))?$`)

// The line as a plain one where it is of small type, as it is otherwise
func plainLine(line string) string {
	if small := smallLine.FindStringSubmatch(line); small != nil {
		return small[1]
	}
	return line
}

// Whether the line only divides, three or more of one of the marks Markdown divides with, with spaces between them or none
func ruled(line string) bool {
	if len(line)-len(strings.TrimLeft(line, " ")) > 3 {
		return false
	}
	marks := strings.Join(strings.Fields(line), "")
	return len(marks) >= 3 && strings.Trim(marks, marks[:1]) == "" && strings.Contains("-*_", marks[:1])
}

// Whether the line starts an item of a list
func listed(line string) bool {
	return bulletLine.MatchString(line) || orderedLine.MatchString(line)
}

// The Markdown of a reply as blocks of Slack: paragraphs as sections in Slack's own marks, blocks of code, lines that divide, headings,
// a table as a table of Slack, quotes and lists as rich text. Nil for nothing, and for a reply of more blocks than a message shows. Slack
// shows one table in a message, so any after the first is set as text in a block of code
func layout(markdown string) []laid {
	if strings.TrimSpace(markdown) == "" {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	var blocks []laid
	var paragraph []string
	tabled := false
	flush := func() {
		text := strings.TrimSpace(strings.Join(paragraph, "\n"))
		paragraph = nil
		if text == "" {
			return
		}
		for _, part := range pieces(markup.Render(text, markup.Slack), sectionLimit) {
			blocks = append(blocks, laid{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": part}})
		}
	}
	for i := 0; i < len(lines); {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			flush()
			i++
			continue
		}
		if fence := fenceLine.FindStringSubmatch(line); fence != nil {
			flush()
			var body []string
			for i++; i < len(lines) && !strings.HasPrefix(strings.TrimLeftFunc(lines[i], unicode.IsSpace), fence[1]); i++ {
				body = append(body, lines[i])
			}
			i++
			blocks = append(blocks, preformatted(strings.Join(body, "\n")))
			continue
		}
		if ruled(line) {
			flush()
			blocks = append(blocks, laid{"type": "divider"})
			i++
			continue
		}
		if heading := headingLine.FindStringSubmatch(line); heading != nil {
			flush()
			if block := headed(heading[2]); block != nil {
				blocks = append(blocks, block)
			}
			i++
			continue
		}
		if strings.Contains(line, "|") && i+1 < len(lines) && tableRule.MatchString(lines[i+1]) {
			flush()
			rule, rows := lines[i+1], []string{line}
			for i += 2; i < len(lines) && strings.Contains(lines[i], "|") && strings.TrimSpace(lines[i]) != ""; i++ {
				rows = append(rows, lines[i])
			}
			if table := tabulated(rows, rule); table != nil && !tabled {
				blocks, tabled = append(blocks, table), true
			} else {
				blocks = append(blocks, preformatted(aligned(rows)))
			}
			continue
		}
		if quoteLine.MatchString(line) {
			flush()
			var quoted []string
			for ; i < len(lines); i++ {
				found := quoteLine.FindStringSubmatch(lines[i])
				if found == nil {
					break
				}
				quoted = append(quoted, plainLine(found[1]))
			}
			blocks = append(blocks, quote(quoted))
			continue
		}
		if listed(line) {
			flush()
			var items []item
		collect:
			for i < len(lines) {
				bullet, ordered := bulletLine.FindStringSubmatch(lines[i]), orderedLine.FindStringSubmatch(lines[i])
				switch {
				case bullet != nil:
					items = append(items, item{depth(bullet[1]), false, bullet[2]})
					i++
				case ordered != nil:
					items = append(items, item{depth(ordered[1]), true, ordered[3]})
					i++
				case strings.TrimSpace(lines[i]) != "" && (strings.HasPrefix(lines[i], " ") || strings.HasPrefix(lines[i], "\t")) && len(items) > 0:
					items[len(items)-1].text += " " + strings.TrimSpace(lines[i])
					i++
				case strings.TrimSpace(lines[i]) == "" && len(items) > 0:
					next := i + 1
					for next < len(lines) && strings.TrimSpace(lines[next]) == "" {
						next++
					}
					if next >= len(lines) || !listed(lines[next]) {
						break collect
					}
					i = next
				default:
					break collect
				}
			}
			blocks = append(blocks, list(items))
			continue
		}
		paragraph = append(paragraph, line)
		i++
	}
	flush()
	if len(blocks) == 0 || len(blocks) > mostBlocks {
		return nil
	}
	return blocks
}

// The text in parts of at most so many characters, cut at a line end where one is near, else right at the limit, a block of code cut
// in two closed in the part it starts in and opened again in the next
func pieces(text string, limit int) []string {
	runes := []rune(text)
	if len(runes) <= limit {
		return []string{text}
	}
	fenced := strings.Contains(text, "```")
	room := limit
	if fenced {
		room = max(limit-8, limit/2, 1)
	}
	var out []string
	for len(runes) > room {
		cut := -1
		for k := min(room, len(runes)) - 1; k >= 0; k-- {
			if runes[k] == '\n' {
				cut = k
				break
			}
		}
		if cut <= 0 {
			cut = room
		}
		out = append(out, string(runes[:cut]))
		runes = []rune(strings.TrimLeft(string(runes[cut:]), "\n"))
	}
	if len(runes) > 0 {
		out = append(out, string(runes))
	}
	if len(out) > 1 && fenced {
		open := false
		for i, part := range out {
			if open {
				part = "```\n" + part
			}
			if open = strings.Count(part, "```")%2 == 1; open {
				part += "\n```"
			}
			out[i] = part
		}
	}
	return out
}

// A heading as a block of plain text, the marks of bold and code gone and as much of it as a heading holds; nil where nothing is left
func headed(text string) laid {
	clean := strings.TrimSpace(strings.Map(func(r rune) rune {
		if strings.ContainsRune("*_~`", r) {
			return -1
		}
		return r
	}, text))
	if clean == "" {
		return nil
	}
	return laid{"type": "header", "text": map[string]any{"type": "plain_text", "text": strs.Fit(clean, headingLimit, "…"), "emoji": true}}
}

// A block of rich text that holds one element of the kind, made of the elements given
func rich(kind string, elements []any) laid {
	return laid{"type": "rich_text", "elements": []any{map[string]any{"type": kind, "elements": filled(elements)}}}
}

// The elements without text that holds nothing, a space where nothing is left, as Slack takes no element without any
func filled(elements []any) []any {
	var out []any
	for _, element := range elements {
		if held := object(element); str(held["type"]) == "text" && str(held["text"]) == "" {
			continue
		}
		out = append(out, element)
	}
	if len(out) == 0 {
		return []any{map[string]any{"type": "text", "text": " "}}
	}
	return out
}

// A block of code or of text set as it was written
func preformatted(text string) laid {
	return rich("rich_text_preformatted", []any{map[string]any{"type": "text", "text": strings.TrimRight(text, "\n")}})
}

// Lines quoted from someone, as one block of rich text
func quote(lines []string) laid {
	var elements []any
	for i, line := range lines {
		if i > 0 {
			elements = append(elements, map[string]any{"type": "text", "text": "\n"})
		}
		elements = append(elements, inlines(line)...)
	}
	return rich("rich_text_quote", elements)
}

// One item of a list: how deep it is set in, whether it is numbered, and its words
type item struct {
	depth   int
	ordered bool
	text    string
}

// How deep an item of a list is set in by the spaces before it: a level for every two spaces, a tab counting four, five levels at most
func depth(spaces string) int {
	width := 0
	for _, r := range spaces {
		if r == '\t' {
			width += 4
		} else {
			width++
		}
	}
	return min(width/2, 5)
}

// Items of lists as one block of rich text, each run of items of one depth and kind a list of its own
func list(items []item) laid {
	var lists []any
	var current map[string]any
	for i, it := range items {
		if i == 0 || it.depth != items[i-1].depth || it.ordered != items[i-1].ordered {
			style := "bullet"
			if it.ordered {
				style = "ordered"
			}
			current = map[string]any{"type": "rich_text_list", "style": style, "indent": it.depth, "elements": []any{}}
			lists = append(lists, current)
		}
		current["elements"] = append(current["elements"].([]any), map[string]any{"type": "rich_text_section", "elements": filled(inlines(it.text))})
	}
	return laid{"type": "rich_text", "elements": lists}
}

// The cells of a row of a table, a bar written after a backslash kept in its cell
func cellsOf(row string) []string {
	kept := strings.ReplaceAll(strings.Trim(strings.TrimSpace(row), "|"), `\|`, "\x00")
	var out []string
	for _, cell := range strings.Split(kept, "|") {
		out = append(out, strings.ReplaceAll(strings.TrimSpace(cell), "\x00", "|"))
	}
	return out
}

// The rows of a table, each with as many cells as the widest, and how many that is
func padded(rows []string) ([][]string, int) {
	var parsed [][]string
	columns := 0
	for _, row := range rows {
		if strings.TrimSpace(row) == "" {
			continue
		}
		cells := cellsOf(row)
		parsed, columns = append(parsed, cells), max(columns, len(cells))
	}
	for i := range parsed {
		for len(parsed[i]) < columns {
			parsed[i] = append(parsed[i], "")
		}
	}
	return parsed, columns
}

// A table of Markdown as a table of Slack, its columns aligned as the line under its head says, each cell rich text; nil for one past
// the rows, the columns or the characters a table of Slack holds
func tabulated(rows []string, rule string) laid {
	parsed, columns := padded(rows)
	if len(parsed) == 0 || len(parsed) > tableRows || columns > tableColumns {
		return nil
	}
	total := 0
	for _, row := range parsed {
		for _, cell := range row {
			total += utf8.RuneCountInString(cell)
		}
	}
	if total > tableChars {
		return nil
	}
	var aligns []any
	last := -1
	for i, cell := range strings.Split(strings.Trim(strings.TrimSpace(rule), "|"), "|") {
		cell = strings.TrimSpace(cell)
		align := "left"
		switch left, right := strings.HasPrefix(cell, ":"), strings.HasSuffix(cell, ":"); {
		case left && right:
			align = "center"
		case right:
			align = "right"
		}
		if i < columns {
			aligns = append(aligns, map[string]any{"align": align})
			if align != "left" {
				last = i
			}
		}
	}
	var table []any
	for _, row := range parsed {
		cells := make([]any, len(row))
		for i, cell := range row {
			cells[i] = rich("rich_text_section", inlines(cell))
		}
		table = append(table, cells)
	}
	block := laid{"type": "table", "rows": table}
	if last >= 0 {
		block["column_settings"] = aligns[:last+1]
	}
	return block
}

// The rows of a table as lines of text with their columns in line, a rule under the head
func aligned(rows []string) string {
	parsed, columns := padded(rows)
	if len(parsed) == 0 {
		return strings.Join(rows, "\n")
	}
	widths := make([]int, columns)
	for _, row := range parsed {
		for i, cell := range row {
			widths[i] = max(widths[i], utf8.RuneCountInString(cell))
		}
	}
	var out []string
	for n, row := range parsed {
		cells := make([]string, columns)
		for i, cell := range row {
			cells[i] = cell + strings.Repeat(" ", widths[i]-utf8.RuneCountInString(cell))
		}
		out = append(out, strings.TrimRightFunc(strings.Join(cells, " | "), unicode.IsSpace))
		if n == 0 {
			rule := make([]string, columns)
			for i, width := range widths {
				rule[i] = strings.Repeat("-", width)
			}
			out = append(out, strings.Join(rule, "-+-"))
		}
	}
	return strings.Join(out, "\n")
}

// What within a line of Markdown is shown its own way in rich text
var (
	codeSpan   = regexp.MustCompile("`([^`]+)`")
	linkSpan   = regexp.MustCompile(`\[([^\]]+)\]\(([^()\s]+(?:\([^()]*\)[^()\s]*)*)\)`)
	slackSpan  = regexp.MustCompile(`<([a-zA-Z][a-zA-Z0-9+.\-]*:[^>|]+)(?:\|([^>]+))?>`)
	calledSpan = regexp.MustCompile(`<(@[A-Z0-9]+|#[A-Z0-9]+|!subteam\^[A-Z0-9]+|!(?:here|channel|everyone))(?:\|[^>]*)?>`)
	boldSpan   = regexp.MustCompile(`(?:\*\*|__)(.+?)(?:\*\*|__)`)
	struckSpan = regexp.MustCompile(`~~(.+?)~~`)
)

// The style of words in rich text with one more of its marks
func styledWith(style map[string]bool, mark string) map[string]bool {
	out := map[string]bool{mark: true}
	for key, on := range style {
		out[key] = on
	}
	return out
}

// Where an italic span of a line starts and ends, with what it holds: a star or an underscore that is no part of a double one and is not
// followed by a space, up to the next that is not after a space and not part of a double one
func italic(text string) (start, end int, inner string, ok bool) {
	marks := "*_"
	for i := 0; i+1 < len(text); i++ {
		if !strings.ContainsRune(marks, rune(text[i])) || i > 0 && strings.ContainsRune(marks, rune(text[i-1])) ||
			strings.ContainsRune(marks+" \t\n", rune(text[i+1])) {
			continue
		}
		for j := i + 2; j < len(text); j++ {
			if strings.ContainsRune(marks, rune(text[j])) && !strings.ContainsRune(marks+" \t\n", rune(text[j-1])) &&
				(j+1 == len(text) || !strings.ContainsRune(marks, rune(text[j+1]))) {
				return i, j + 1, text[i+1 : j], true
			}
		}
	}
	return 0, 0, "", false
}

// The elements of rich text a line of Markdown is shown in: code, links, people and channels as Slack names them, and bold, italic and
// struck words, each in its style; the line as text where it holds none of them
func inlines(text string) []any {
	var out []any
	words := func(text string, style map[string]bool) {
		if text == "" {
			return
		}
		element := map[string]any{"type": "text", "text": text}
		if len(style) > 0 {
			element["style"] = style
		}
		out = append(out, element)
	}
	linked := func(address, label string, style map[string]bool) {
		element := map[string]any{"type": "link", "url": address, "text": label}
		if len(style) > 0 {
			element["style"] = style
		}
		out = append(out, element)
	}
	var emphasis func(text string, style map[string]bool)
	emphasis = func(text string, style map[string]bool) {
		if text == "" {
			return
		}
		for _, span := range []struct {
			re   *regexp.Regexp
			mark string
		}{{boldSpan, "bold"}, {struckSpan, "strike"}} {
			if found := span.re.FindStringSubmatchIndex(text); found != nil {
				emphasis(text[:found[0]], style)
				emphasis(text[found[2]:found[3]], styledWith(style, span.mark))
				emphasis(text[found[1]:], style)
				return
			}
		}
		if start, end, inner, ok := italic(text); ok {
			emphasis(text[:start], style)
			emphasis(inner, styledWith(style, "italic"))
			emphasis(text[end:], style)
			return
		}
		at := 0
		for _, found := range calledSpan.FindAllStringSubmatchIndex(text, -1) {
			words(text[at:found[0]], style)
			switch body := text[found[2]:found[3]]; {
			case strings.HasPrefix(body, "@"):
				out = append(out, map[string]any{"type": "user", "user_id": body[1:]})
			case strings.HasPrefix(body, "#"):
				out = append(out, map[string]any{"type": "channel", "channel_id": body[1:]})
			case strings.HasPrefix(body, "!subteam^"):
				out = append(out, map[string]any{"type": "usergroup", "usergroup_id": strings.TrimPrefix(body, "!subteam^")})
			default:
				out = append(out, map[string]any{"type": "broadcast", "range": body[1:]})
			}
			at = found[1]
		}
		words(text[at:], style)
	}
	slackLinks := func(text string, style map[string]bool) {
		at := 0
		for _, found := range slackSpan.FindAllStringSubmatchIndex(text, -1) {
			emphasis(text[at:found[0]], style)
			address := text[found[2]:found[3]]
			label := address
			if found[4] >= 0 {
				label = text[found[4]:found[5]]
			}
			linked(address, label, style)
			at = found[1]
		}
		emphasis(text[at:], style)
	}
	links := func(text string, style map[string]bool) {
		at := 0
		for _, found := range linkSpan.FindAllStringSubmatchIndex(text, -1) {
			// A picture written as a link, after an exclamation mark, stays as it was written
			if found[0] > 0 && text[found[0]-1] == '!' {
				continue
			}
			slackLinks(text[at:found[0]], style)
			linked(text[found[4]:found[5]], text[found[2]:found[3]], style)
			at = found[1]
		}
		slackLinks(text[at:], style)
	}
	at := 0
	for _, found := range codeSpan.FindAllStringSubmatchIndex(text, -1) {
		links(text[at:found[0]], nil)
		words(text[found[2]:found[3]], map[string]bool{"code": true})
		at = found[1]
	}
	links(text[at:], nil)
	if len(out) == 0 {
		return []any{map[string]any{"type": "text", "text": text}}
	}
	return out
}
