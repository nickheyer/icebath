package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// besideBudget limits total characters appended for Block Kit payloads and link previews per message; tableLimit bounds each table block.
const (
	besideBudget = 6000
	tableLimit   = 20000
)

// object casts value to a JSON object map, or nil.
func object(value any) map[string]any {
	held, _ := value.(map[string]any)
	return held
}

// array casts value to a JSON slice, or nil.
func array(value any) []any {
	held, _ := value.([]any)
	return held
}

// str casts value to a string, or empty.
func str(value any) string {
	held, _ := value.(string)
	return held
}

// truthy casts value to a bool, or false.
func truthy(value any) bool {
	held, _ := value.(bool)
	return held
}

// said builds incoming message text from its primary mrkdwn, non-duplicate rich blocks, pruned Block Kit JSON, previews, and the
// forwarded or linked messages it shares. own lists every bot user ID this app posts as.
func said(m posted, self string, own []string) string {
	text := m.Text
	if extra := strings.TrimSpace(fresh(m.Blocks, text, self)); extra != "" {
		text = strings.TrimSpace(strings.TrimSpace(text) + "\n" + extra)
	}
	if payload := payloadOf(m.Blocks, besideBudget); payload != "" {
		text = strings.TrimSpace(strings.TrimSpace(text) + "\n\n" + payload)
	}
	return withShared(previewed(text, m.Attachments), m.Attachments, own)
}

// recounted formats a historical message with block text, previews, shared messages, block URLs, file markers, and reactions.
func recounted(m posted, self string, own []string) string {
	text := strings.TrimSpace(m.Text)
	if self != "" {
		text = strings.TrimSpace(strings.ReplaceAll(text, "<@"+self+">", ""))
	}
	var extras []string
	unseen := func(piece, base string) bool {
		return !strings.Contains(base, piece) && !slices.ContainsFunc(extras, func(extra string) bool { return strings.Contains(extra, piece) })
	}
	if len(m.Blocks) > 0 {
		if rich := strings.TrimSpace(fresh(m.Blocks, text, self)); rich != "" {
			extras = append(extras, rich)
		}
		for _, raw := range m.Blocks {
			block := object(raw)
			switch str(block["type"]) {
			case "section", "header", "context":
			default:
				continue
			}
			if words := strings.TrimSpace(str(object(block["text"])["text"])); words != "" && unseen(words, text) {
				extras = append(extras, words)
			}
		}
	}
	if previews := strings.TrimSpace(attachmentText(m.Attachments, own, text)); previews != "" && unseen(previews, text) {
		extras = append(extras, previews)
	}
	if len(m.Blocks) > 0 {
		plain := unescape().Replace(text)
		var addresses []string
		for _, address := range addressesOf(m.Blocks) {
			if unseen(address, plain) {
				addresses = append(addresses, address)
			}
		}
		if len(addresses) > 0 {
			extras = append(extras, "URLs: "+strings.Join(addresses, ", "))
		}
	}
	var files []string
	for _, f := range m.Files {
		files = append(files, fileMark(f))
	}
	if len(files) > 0 {
		extras = append(extras, strings.Join(files, " "))
	}
	if len(extras) > 0 {
		text = strings.TrimSpace(text + "\n" + strings.Join(extras, "\n"))
	}
	if marks := marksOf(m); marks != "" {
		text = strings.TrimSpace(text + " " + marks)
	}
	return text
}

// fileNameBreaks matches characters that would break bracketed file markers.
var fileNameBreaks = lazyRegexp(`[\r\n\[\]]+`)

// fileMark renders a file attachment summary marker for chat history.
func fileMark(f attached) string {
	name := strings.TrimSpace(fileNameBreaks().ReplaceAllString(strs.Filled(f.Name, f.Title, f.ID), " "))
	if name == "" {
		name = "file"
	}
	for _, kind := range []string{"image", "video", "audio"} {
		if strings.HasPrefix(f.MIME, kind+"/") {
			return "[" + kind + ": " + name + "]"
		}
	}
	if f.MIME != "" {
		return "[file: " + name + " (" + f.MIME + ")]"
	}
	return "[file: " + name + "]"
}

// markNameBreaks strips characters disallowed inside bracketed reaction summaries.
var markNameBreaks = lazyRegexp(`[^\w+'\-:]+`)

// marksOf formats a message's reactions as a summary suffix, or empty if none exist.
func marksOf(m posted) string {
	var marks []string
	breaks := markNameBreaks()
	for _, mark := range m.Reactions {
		name := strings.Trim(breaks.ReplaceAllString(mark.Name, ""), ":")
		if name == "" {
			continue
		}
		if mark.Count > 1 {
			marks = append(marks, ":"+name+":×"+strconv.Itoa(mark.Count))
		} else {
			marks = append(marks, ":"+name+":")
		}
	}
	if len(marks) == 0 {
		return ""
	}
	return "[reactions: " + strings.Join(marks, " ") + "]"
}

// mentions reports whether any non-quoted block element mentions person.
func mentions(blocks []any, person string) bool {
	if person == "" {
		return false
	}
	var walk func(node any, quoted bool) bool
	walk = func(node any, quoted bool) bool {
		switch held := node.(type) {
		case []any:
			return slices.ContainsFunc(held, func(item any) bool { return walk(item, quoted) })
		case map[string]any:
			kind := str(held["type"])
			quoted = quoted || kind == "rich_text_quote"
			if kind == "user" && !quoted && str(held["user_id"]) == person {
				return true
			}
			for _, key := range []string{"elements", "element"} {
				if child, ok := held[key]; ok && walk(child, quoted) {
					return true
				}
			}
		}
		return false
	}
	return walk(blocks, false)
}

// blockText converts Slack rich_text and table blocks into plain Markdown lines.
func blockText(blocks []any) string {
	var parts []string
	line := func(text string, depth int, bullet string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		prefix := ""
		if depth > 0 {
			prefix = strings.Repeat(">", depth) + " "
		}
		parts = append(parts, strings.TrimRightFunc(prefix+bullet+text, unicode.IsSpace))
	}
	var walk func(elements []any, depth int, bullet string)
	walk = func(elements []any, depth int, bullet string) {
		for _, raw := range elements {
			element := object(raw)
			switch str(element["type"]) {
			case "rich_text_section":
				line(inlined(array(element["elements"])), depth, bullet)
			case "rich_text_quote":
				walk(array(element["elements"]), depth+1, "")
			case "rich_text_list":
				for i, item := range array(element["elements"]) {
					mark := strconv.Itoa(i+1) + ". "
					if str(element["style"]) == "bullet" {
						mark = "• "
					}
					walk([]any{item}, depth, mark)
				}
			case "rich_text_preformatted":
				var code []string
				for _, raw := range array(element["elements"]) {
					child := object(raw)
					text := inlined([]any{child})
					if str(child["type"]) == "rich_text_section" {
						text = inlined(array(child["elements"]))
					}
					if text != "" {
						code = append(code, text)
					}
				}
				if joined := strings.Join(code, "\n"); joined != "" {
					line("```"+str(element["language"])+"\n"+joined+"\n```", depth, bullet)
				}
			default:
				line(inlined([]any{element}), depth, bullet)
			}
		}
	}
	for _, raw := range blocks {
		block := object(raw)
		switch str(block["type"]) {
		case "rich_text":
			walk(array(block["elements"]), 0, "")
		case "table":
			if table := tableText(block, tableLimit); table != "" {
				parts = append(parts, table)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// inlined renders all rich_text inline elements as mrkdwn text.
func inlined(elements []any) string {
	var out strings.Builder
	for _, element := range elements {
		out.WriteString(inline(object(element)))
	}
	return out.String()
}

// inline converts one Slack rich_text inline element to mrkdwn text.
func inline(element map[string]any) string {
	kind := str(element["type"])
	switch kind {
	case "text":
		return str(element["text"])
	case "color":
		return str(element["value"])
	case "channel":
		return "<#" + str(element["channel_id"]) + ">"
	case "user":
		return "<@" + str(element["user_id"]) + ">"
	case "usergroup":
		return "<!subteam^" + str(element["usergroup_id"]) + ">"
	case "team":
		return "<!team^" + str(element["team_id"]) + ">"
	case "emoji":
		return ":" + str(element["name"]) + ":"
	case "broadcast":
		if reach, ok := element["range"]; ok {
			return "<!" + str(reach) + ">"
		}
		return "<!here>"
	case "date":
		if fallback := str(element["fallback"]); fallback != "" {
			return fallback
		}
	}
	address, label := str(element["url"]), str(element["text"])
	if label == "" {
		label = str(element["fallback"])
	}
	if address == "" && kind == "message_mention" {
		if channel, ts := str(element["channel_id"]), str(element["message_ts"]); channel != "" && ts != "" {
			address = "archives/" + channel + "/p" + strings.ReplaceAll(ts, ".", "")
		}
	}
	if address != "" {
		if label != "" && label != address {
			return label + " (" + address + ")"
		}
		return address
	}
	return label
}

// tableText formats a Slack table block as pipe-delimited lines, truncating past limit.
func tableText(block map[string]any, limit int) string {
	var lines []string
	for _, raw := range array(block["rows"]) {
		row := array(raw)
		if row == nil {
			continue
		}
		cells := make([]string, len(row))
		for i, cell := range row {
			cells[i] = cellText(cell)
		}
		if shown := strings.Join(cells, " | "); strings.Trim(shown, " |") != "" {
			lines = append(lines, shown)
		}
	}
	text := strings.Join(lines, "\n")
	if utf8.RuneCountInString(text) > limit {
		text = strings.TrimRightFunc(strs.Head(text, max(limit-20, 0)), unicode.IsSpace) + "\n[table truncated]"
	}
	return text
}

// cellText extracts and space-joins all text fragments inside a table cell.
func cellText(cell any) string {
	var words []string
	var visit func(node any)
	visit = func(node any) {
		switch held := node.(type) {
		case []any:
			for _, item := range held {
				visit(item)
			}
		case map[string]any:
			if text := str(held["text"]); text != "" {
				words = append(words, text)
			}
			for _, key := range slices.Sorted(maps.Keys(held)) {
				visit(held[key])
			}
		}
	}
	visit(cell)
	return strings.TrimSpace(strings.Join(words, " "))
}

// attachmentText extracts text from forwarded and linked messages first, under the same budget and deduplication against seen as
// incoming messages, then from link previews and alert attachments. Other message unfurls echo the bot's own posts and are skipped.
func attachmentText(attachments []any, own []string, seen string) string {
	lines := sharedSections(attachments, own, seen)
	for _, raw := range attachments {
		attachment := object(raw)
		if attachment == nil || truthy(attachment["is_msg_unfurl"]) || forward(attachment) {
			continue
		}
		var found []string
		for _, key := range []string{"pretext", "title", "text"} {
			if words := str(attachment[key]); words != "" {
				found = append(found, words)
			}
		}
		for _, raw := range array(attachment["fields"]) {
			field := object(raw)
			for _, key := range []string{"title", "value"} {
				if words := str(field[key]); words != "" {
					found = append(found, words)
				}
			}
		}
		if text := blockText(array(attachment["blocks"])); text != "" {
			found = append(found, text)
		}
		if len(found) == 0 {
			if words := str(attachment["fallback"]); words != "" {
				found = append(found, words)
			}
		}
		lines = append(lines, found...)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// previewed appends link previews and alert attachments to text within besideBudget. Message unfurls and forwards are left to
// withShared.
func previewed(text string, attachments []any) string {
	budget := besideBudget
	var sections []string
	for _, raw := range attachments {
		attachment := object(raw)
		if attachment == nil || truthy(attachment["is_msg_unfurl"]) || forward(attachment) {
			continue
		}
		title, address := str(attachment["title"]), str(attachment["title_link"])
		if address == "" {
			address = str(attachment["from_url"])
		}
		body := str(attachment["text"])
		if body == "" {
			body = str(attachment["fallback"])
		}
		body = elided(strings.TrimSpace(body), max(budget, 0))
		budget -= utf8.RuneCountInString(body)
		header := ""
		switch {
		case title != "" && address != "":
			header = "📎 [" + title + "](" + address + ")"
		case title != "" || address != "":
			header = "📎 " + title + address
		}
		nested := ""
		if budget > 0 {
			nested = blockText(array(attachment["blocks"]))
			if length := utf8.RuneCountInString(nested); length > budget && budget <= utf8.RuneCountInString(leftOut(length)) {
				nested = ""
			}
			nested = elided(nested, budget)
		}
		if nested != "" && !strings.Contains(body, nested) {
			budget -= utf8.RuneCountInString(nested)
			body = strings.TrimSpace(body + "\n" + nested)
		}
		var section string
		switch {
		case header != "" && body != "":
			section = header + "\n   " + body
		case header != "":
			section = header
		case body != "":
			section = "📎 " + body
		default:
			continue
		}
		if strings.Contains(text, section) {
			continue
		}
		if footer := str(attachment["footer"]); footer != "" {
			section += "\n   _" + footer + "_"
		}
		sections = append(sections, section)
	}
	if len(sections) == 0 {
		return text
	}
	return strings.TrimSpace(strings.TrimSpace(text) + "\n\n" + strings.Join(sections, "\n\n"))
}

// leftOut returns the truncation marker appended when attachment or block text exceeds its character budget.
func leftOut(characters int) string {
	return fmt.Sprintf(" [...%d more characters]", characters)
}

// elided truncates text to fit within limit characters using leftOut.
func elided(text string, limit int) string {
	total := utf8.RuneCountInString(text)
	if total <= limit {
		return text
	}
	keep := limit - utf8.RuneCountInString(leftOut(total))
	if keep <= 0 {
		return strings.TrimSpace(leftOut(total))
	}
	head := strings.TrimRightFunc(strs.Head(text, keep), unicode.IsSpace)
	return head + leftOut(total-utf8.RuneCountInString(head))
}

// blockScalar reports whether pruning a non-text Block Kit payload copies the value under key unchanged.
func blockScalar(key string) bool {
	switch key {
	case "type", "block_id", "action_id", "style", "dispatch_action", "optional", "multiple", "emoji":
		return true
	}
	return false
}

// blockNested reports whether pruning a non-text Block Kit payload walks into the value under key.
func blockNested(key string) bool {
	switch key {
	case "text", "title", "description", "label", "placeholder", "accessory", "fields", "elements", "options", "option_groups", "confirm",
		"submit", "close", "hint":
		return true
	}
	return false
}

// payloadOf formats non-text Block Kit blocks (such as buttons and sections) as truncated JSON, or empty if only text/table blocks exist.
func payloadOf(blocks []any, limit int) string {
	var shown []any
	for _, raw := range blocks {
		if kind := str(object(raw)["type"]); kind != "rich_text" && kind != "table" {
			shown = append(shown, raw)
		}
	}
	if len(shown) == 0 {
		return ""
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if encoder.Encode(pruned(shown)) != nil {
		return ""
	}
	return "[Slack Block Kit payload for this message]\n```json\n" + elided(strings.TrimSpace(out.String()), limit) + "\n```"
}

// pruned recursively filters Block Kit structures down to displayable fields.
func pruned(value any) any {
	switch held := value.(type) {
	case []any:
		out := []any{}
		for _, item := range held {
			if kept := pruned(item); !hollow(kept) {
				out = append(out, kept)
			}
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for key, item := range held {
			switch {
			case blockScalar(key):
				out[key] = item
			case blockNested(key):
				if kept := pruned(item); !hollow(kept) {
					out[key] = kept
				}
			}
		}
		return out
	}
	return value
}

// hollow reports whether value is nil or an empty string, slice, or map.
func hollow(value any) bool {
	switch held := value.(type) {
	case nil:
		return true
	case string:
		return held == ""
	case []any:
		return len(held) == 0
	case map[string]any:
		return len(held) == 0
	}
	return false
}

// addressesOf collects unique HTTP(S) URLs from blocks in appearance order.
func addressesOf(blocks []any) []string {
	var found []string
	var walk func(node any)
	walk = func(node any) {
		switch held := node.(type) {
		case map[string]any:
			for _, key := range []string{"url", "image_url", "external_url"} {
				address := str(held[key])
				if (strings.HasPrefix(address, "http://") || strings.HasPrefix(address, "https://")) && !slices.Contains(found, address) {
					found = append(found, address)
				}
			}
			for _, key := range slices.Sorted(maps.Keys(held)) {
				walk(held[key])
			}
		case []any:
			for _, item := range held {
				walk(item)
			}
		}
	}
	walk(blocks)
	return found
}

// Normalization patterns for comparing block text against fallback message text.
var (
	slackLink   = lazyRegexp(`<([a-zA-Z][a-zA-Z0-9+.\-]*:[^>|]+)(?:\|([^>]+))?>`)
	slackDate   = lazyRegexp(`<!date\^([^>|]*)(?:\|([^>]*))?>`)
	permalinked = lazyRegexp(`https?://[^\s/]+/(archives/[A-Za-z0-9]+/p\d+)(?:\?[^\s)]*)?`)
	labelled    = lazyRegexp(`<([@#!][^>|]*)\|[^>]*>`)
	fencedCode  = lazyRegexp("(?s)\\n*```[ \\t]*\\n?(.*?)\\n?[ \\t]*```\\n*")
	inlineCode  = lazyRegexp("`([^`\\n]+)`")
	styled      = sync.OnceValue(func() []*regexp.Regexp {
		return []*regexp.Regexp{regexp.MustCompile(`\*([^\n]+?)\*`), regexp.MustCompile(`_([^\n]+?)_`), regexp.MustCompile(`~([^\n]+?)~`)}
	})
	spaced = lazyRegexp(`\s+`)
)

// plainOf normalizes Slack mrkdwn (links, dates, mentions, code, styles, whitespace) for deduplication against block text.
func plainOf(text, self string) string {
	links, dates := slackLink(), slackDate()
	plain := links.ReplaceAllStringFunc(unescape().Replace(text), func(link string) string {
		parts := links.FindStringSubmatch(link)
		if parts[2] != "" && parts[2] != parts[1] {
			return parts[2] + " (" + parts[1] + ")"
		}
		return parts[1]
	})
	plain = dates.ReplaceAllStringFunc(plain, func(date string) string {
		parts := dates.FindStringSubmatch(date)
		if parts[2] != "" {
			return parts[2]
		}
		if fields := strings.Split(parts[1], "^"); len(fields) > 2 {
			return fields[2]
		}
		return ""
	})
	plain = labelled().ReplaceAllString(permalinked().ReplaceAllString(plain, "$1"), "<$1>")
	if self != "" {
		plain = strings.ReplaceAll(plain, "<@"+self+">", "")
	}
	plain = inlineCode().ReplaceAllString(fencedCode().ReplaceAllString(plain, "$1"), "$1")
	styles := styled()
	for {
		unstyled := plain
		for _, style := range styles {
			unstyled = style.ReplaceAllString(unstyled, "$1")
		}
		if unstyled == plain {
			break
		}
		plain = unstyled
	}
	return strings.TrimSpace(spaced().ReplaceAllString(plain, " "))
}

// fresh extracts rich_text elements and table blocks not already duplicated in primary message text.
func fresh(blocks []any, primary, self string) string {
	whole := plainOf(primary, self)
	fenced := map[string]bool{}
	for _, block := range fencedCode().FindAllString(primary, -1) {
		fenced[plainOf(block, self)] = true
	}
	var parts []string
	for _, raw := range blocks {
		block := object(raw)
		switch str(block["type"]) {
		case "table":
			if table := tableText(block, tableLimit); table != "" {
				parts = append(parts, table)
			}
			continue
		case "rich_text":
		default:
			continue
		}
		for _, element := range array(block["elements"]) {
			shown := strings.TrimSpace(blockText([]any{map[string]any{"type": "rich_text", "elements": []any{element}}}))
			if shown == "" {
				continue
			}
			plain := plainOf(shown, self)
			repeated := plain == whole || strings.Contains(whole, plain)
			if str(object(element)["type"]) == "rich_text_preformatted" {
				repeated = fenced[plain]
			}
			if plain != "" && repeated {
				continue
			}
			parts = append(parts, shown)
		}
	}
	return strings.Join(parts, "\n")
}
