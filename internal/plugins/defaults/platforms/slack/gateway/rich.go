package gateway

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/slack-go/slack"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	slackconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/config"
)

// Slack Block Kit limits: 50 blocks per message, 3,000 characters per section, 150 per header block, 12,000 total markdown block chars,
// and 100 rows, 20 columns, and 10,000 chars per table block. Text exceeding a limit is split or degraded rather than truncated.
const (
	mostBlocks    = 50
	sectionLimit  = 3000
	headingLimit  = 150
	markdownLimit = 11500
	tableRows     = 100
	tableColumns  = 20
	tableChars    = 10000
)

// rejections lists Slack error codes indicating block layout failure, triggering fallback to mrkdwn text.
var rejections = []string{"invalid_blocks", "msg_too_long", "too_many_blocks"}

// rejected reports whether Slack rejected the message's Block Kit payload.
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

// laid wraps raw Block Kit JSON objects built from Markdown when slack-go lacks typed block structs.
type laid map[string]any

func (l laid) BlockType() slack.MessageBlockType { return slack.MessageBlockType(str(l["type"])) }

func (l laid) ID() string { return str(l["block_id"]) }

// Rich sends or updates a reply formatted as Slack blocks or Markdown, replacing any active draft flow for final or interim replies.
// Private replies and mrkdwn layout fall back to Send.
func (a *app) Rich(ctx context.Context, place gateway.Chat, into, markdown string, out gateway.Outgoing) (gateway.Sent, bool, error) {
	if out.Private {
		return gateway.Sent{}, false, nil
	}
	// Progress lines and standalone notices bypass the active reply draft flow.
	if f := a.flowOf(place); into == "" && f != nil && (out.Role == gateway.Answer || out.Role == gateway.Interim) {
		a.keep(place, nil)
		return a.commit(ctx, place, f, markdown, out)
	}
	shown := called(markdown, out.Mentions)
	set := a.laidOut(shown)
	// Replies exceeding Slack's single-message limit fall back to multi-message Send splitting.
	text := markup.Render(shown, markup.Slack)
	if set == nil || utf8.RuneCountInString(text) > messageLimit {
		return gateway.Sent{}, false, nil
	}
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

// unshown interprets block-send failures for the gateway: rejected layouts fall back to Send immediately, API refusals settle, and transport errors retry later.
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

// commit finalizes an active streamed or updated draft reply into its completed blocks or mrkdwn text, or deletes and falls back to Send if it no longer fits.
func (a *app) commit(ctx context.Context, place gateway.Chat, f *flow, markdown string, out gateway.Outgoing) (gateway.Sent, bool, error) {
	w := a.at(place)
	fitting := func(markdown string) bool {
		return utf8.RuneCountInString(markup.Render(called(markdown, out.Mentions), markup.Slack)) <= messageLimit
	}
	fits := fitting(markdown)
	// held is the text for the final message timestamp: either the active stream segment or the entire reply.
	held, streamed := markdown, false
	switch {
	case f.native && strings.HasPrefix(markdown, f.sent) && fitting(markdown[f.base:]):
		if err := a.grow(ctx, w, place, f, markdown); err != nil {
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to finish streaming final Slack reply")
			a.gone(ctx, w, place, f)
			return gateway.Sent{}, false, nil
		}
		if err := a.end(ctx, w, place, f); err != nil {
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to stop Slack stream")
		}
		held, streamed = markdown[f.base:], true
	case f.native && len(f.before) == 0 && fits:
		if err := a.end(ctx, w, place, f); err != nil {
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to stop Slack stream")
		}
	case !f.native && fits:
	default:
		a.gone(ctx, w, place, f)
		return gateway.Sent{}, false, nil
	}
	ids := append(slices.Clone(f.before), f.ts)
	shown := called(held, out.Mentions)
	set := a.laidOut(shown)
	// A natively streamed mrkdwn reply without user mentions needs no final chat.update.
	if streamed && set == nil && shown == held {
		return gateway.Sent{IDs: ids}, true, nil
	}
	text := markup.Render(shown, markup.Slack)
	_, _, _, err := w.api.UpdateMessageContext(ctx, place.ID, f.ts, slack.MsgOptionText(text, false), slack.MsgOptionBlocks(set...))
	if err != nil && set != nil && rejected(err) {
		_, _, _, err = w.api.UpdateMessageContext(ctx, place.ID, f.ts, slack.MsgOptionText(text, false), slack.MsgOptionBlocks())
	}
	if err != nil {
		if streamed {
			// Keep the already-streamed message if finalization fails.
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to finalize streamed Slack reply")
			return gateway.Sent{IDs: ids}, true, nil
		}
		a.gone(ctx, w, place, f)
		return gateway.Sent{}, false, nil
	}
	return gateway.Sent{IDs: ids}, true, nil
}

// laidOut converts markdown to Slack blocks according to the configured layout and appends feedback buttons if enabled. Returns nil for mrkdwn or oversized replies.
func (a *app) laidOut(markdown string) []slack.Block {
	var blocks []slack.Block
	switch a.link.Config.GetString(slackconfig.Layout) {
	case slackconfig.LayoutMarkdown:
		// Render Slack-native Markdown, keeping unsupported extensions like subtext (-#) as plain text.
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

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Block-level Markdown patterns.
var (
	headingLine = lazyRegexp(`^\s{0,3}(#{1,6})\s+(.+?)\s*#*\s*$`)
	fenceLine   = lazyRegexp("^\\s*(`{3,}|~{3,})(.*)$")
	orderedLine = lazyRegexp(`^(\s*)(\d+)[.)]\s+(.*)$`)
	bulletLine  = lazyRegexp(`^(\s*)[-*+]\s+(.*)$`)
	quoteLine   = lazyRegexp(`^\s{0,3}>\s?(.*)$`)
	tableRule   = lazyRegexp(`^\s*\|?\s*:?-{1,}:?\s*(\|\s*:?-{1,}:?\s*)+\|?\s*$`)
)

// smallLine matches Markdown subtext lines (-# ...), which Slack does not style specially.
var smallLine = lazyRegexp(`^\s*-#(?:\s+(.*))?$`)

// plainLine strips the -# subtext marker when present.
func plainLine(line string) string {
	if small := smallLine().FindStringSubmatch(line); small != nil {
		return small[1]
	}
	return line
}

// ruled reports whether line is a Markdown horizontal rule.
func ruled(line string) bool {
	if len(line)-len(strings.TrimLeft(line, " ")) > 3 {
		return false
	}
	marks := strings.Join(strings.Fields(line), "")
	return len(marks) >= 3 && strings.Trim(marks, marks[:1]) == "" && strings.Contains("-*_", marks[:1])
}

// listed reports whether line starts a bulleted or ordered list item.
func listed(line string) bool {
	return bulletLine().MatchString(line) || orderedLine().MatchString(line)
}

// layout converts markdown into Slack Block Kit blocks, returning nil if empty or over mostBlocks.
// Only the first table renders as a native Slack table block; subsequent tables fall back to preformatted code blocks.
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
	fences, headings, rules, quotes := fenceLine(), headingLine(), tableRule(), quoteLine()
	bullets, numbers := bulletLine(), orderedLine()
	for i := 0; i < len(lines); {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			flush()
			i++
			continue
		}
		if fence := fences.FindStringSubmatch(line); fence != nil {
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
		if heading := headings.FindStringSubmatch(line); heading != nil {
			flush()
			blocks = append(blocks, headed(heading[2])...)
			i++
			continue
		}
		if strings.Contains(line, "|") && i+1 < len(lines) && rules.MatchString(lines[i+1]) {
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
		if quotes.MatchString(line) {
			flush()
			var quoted []string
			for ; i < len(lines); i++ {
				found := quotes.FindStringSubmatch(lines[i])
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
				bullet, ordered := bullets.FindStringSubmatch(lines[i]), numbers.FindStringSubmatch(lines[i])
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

// pieces splits text into chunks of at most limit runes at natural boundaries.
func pieces(text string, limit int) []string {
	return gateway.Split(text, limit, func(part string) string { return part }, utf8.RuneCountInString)
}

// headed formats a heading as a header block up to headingLimit runes, or bold mrkdwn section blocks when longer.
func headed(text string) []laid {
	clean := strings.TrimSpace(strings.Map(func(r rune) rune {
		if strings.ContainsRune("*_~`", r) {
			return -1
		}
		return r
	}, text))
	if clean == "" {
		return nil
	}
	if utf8.RuneCountInString(clean) <= headingLimit {
		return []laid{{"type": "header", "text": map[string]any{"type": "plain_text", "text": clean, "emoji": true}}}
	}
	var out []laid
	for _, part := range pieces("*"+escaped().Replace(clean)+"*", sectionLimit) {
		out = append(out, laid{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": part}})
	}
	return out
}

// rich wraps elements in a single-element rich_text block of the given kind.
func rich(kind string, elements []any) laid {
	return laid{"type": "rich_text", "elements": []any{map[string]any{"type": kind, "elements": filled(elements)}}}
}

// filled drops empty text elements and falls back to a single space because Slack rejects empty rich_text element lists.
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

// preformatted builds a rich_text_preformatted block.
func preformatted(text string) laid {
	return rich("rich_text_preformatted", []any{map[string]any{"type": "text", "text": strings.TrimRight(text, "\n")}})
}

// quote builds a rich_text_quote block from quoted lines.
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

// item represents one parsed list item with its nesting depth, ordered flag, and text.
type item struct {
	depth   int
	ordered bool
	text    string
}

// depth computes list indentation level (0-5) from leading spaces and tabs.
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

// list groups consecutive list items of matching depth and style into a rich_text block.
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

// cellsOf splits a Markdown table row into trimmed cells while preserving escaped pipes (\|).
func cellsOf(row string) []string {
	kept := strings.ReplaceAll(strings.Trim(strings.TrimSpace(row), "|"), `\|`, "\x00")
	var out []string
	for _, cell := range strings.Split(kept, "|") {
		out = append(out, strings.ReplaceAll(strings.TrimSpace(cell), "\x00", "|"))
	}
	return out
}

// padded normalizes table rows to equal column width and returns the parsed matrix and column count.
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

// tabulated converts a Markdown table into a Slack table block, or returns nil if it exceeds Slack limits.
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

// aligned renders a Markdown table as fixed-width plain text columns.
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

// Inline Markdown patterns for rich_text parsing.
var (
	codeSpan   = lazyRegexp("`([^`]+)`")
	linkSpan   = lazyRegexp(`\[([^\]]+)\]\(([^()\s]+(?:\([^()]*\)[^()\s]*)*)\)`)
	slackSpan  = lazyRegexp(`<([a-zA-Z][a-zA-Z0-9+.\-]*:[^>|]+)(?:\|([^>]+))?>`)
	calledSpan = lazyRegexp(`<(@[A-Z0-9]+|#[A-Z0-9]+|!subteam\^[A-Z0-9]+|!(?:here|channel|everyone))(?:\|[^>]*)?>`)
	boldSpan   = lazyRegexp(`(?:\*\*|__)(.+?)(?:\*\*|__)`)
	struckSpan = lazyRegexp(`~~(.+?)~~`)
)

// styledWith returns a copy of style with mark enabled.
func styledWith(style map[string]bool, mark string) map[string]bool {
	out := map[string]bool{mark: true}
	for key, on := range style {
		out[key] = on
	}
	return out
}

// italic locates the first valid inline italic span enclosed by single * or _ delimiters.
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

// inlines parses inline Markdown formatting, links, and mentions into Slack rich_text elements.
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
		}{{boldSpan(), "bold"}, {struckSpan(), "strike"}} {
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
		for _, found := range calledSpan().FindAllStringSubmatchIndex(text, -1) {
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
		for _, found := range slackSpan().FindAllStringSubmatchIndex(text, -1) {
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
		for _, found := range linkSpan().FindAllStringSubmatchIndex(text, -1) {
			// Leave Markdown image syntax intact.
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
	for _, found := range codeSpan().FindAllStringSubmatchIndex(text, -1) {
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
