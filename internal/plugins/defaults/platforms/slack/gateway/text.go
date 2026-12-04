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
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most characters of what the blocks and the previews of links of a message say that the agent is shown beside its text, shared among
// them, and most of one table, of the text of one preview, and of the marks people set listed with a message of history
const (
	besideBudget = 6000
	tableLimit   = 20000
	previewLimit = 500
	marksListed  = 8
)

// The value as a JSON object, nil for anything else
func object(value any) map[string]any {
	held, _ := value.(map[string]any)
	return held
}

// The value as a JSON array, nil for anything else
func array(value any) []any {
	held, _ := value.([]any)
	return held
}

// The value as text, empty for anything else
func str(value any) string {
	held, _ := value.(string)
	return held
}

// Whether the value is true
func truthy(value any) bool {
	held, _ := value.(bool)
	return held
}

// The text of a message as it is read when it arrives, with Slack's marks: its own text, then what its blocks say that it does not, then
// what of its blocks is no text as the JSON Slack sent of it, then the previews of its links and the messages it forwards
func said(m posted, self string) string {
	text := m.Text
	if extra := strings.TrimSpace(fresh(m.Blocks, text, self)); extra != "" {
		text = strings.TrimSpace(strings.TrimSpace(text) + "\n" + extra)
	}
	if payload := payloadOf(m.Blocks, besideBudget); payload != "" {
		text = strings.TrimSpace(strings.TrimSpace(text) + "\n\n" + payload)
	}
	return previewed(text, m.Attachments)
}

// The text of a message as the history of its chat tells it, with Slack's marks: its own text, then what its blocks say that it does not,
// the words of the sections and headings of its blocks, what its previews and the messages it forwards say, the addresses its blocks
// lead to, a mark for each of its files, and the marks people set on it
func recounted(m posted, self string) string {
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
	if previews := strings.TrimSpace(attachmentText(m.Attachments)); previews != "" && unseen(previews, text) {
		extras = append(extras, previews)
	}
	if len(m.Blocks) > 0 {
		plain := unescape.Replace(text)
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

// What in the name of a file would break the mark it is told in
var fileNameBreaks = regexp.MustCompile(`[\r\n\[\]]+`)

// A file of a message of history as a short mark: what kind of file it is and its name
func fileMark(f attached) string {
	name := strings.TrimSpace(fileNameBreaks.ReplaceAllString(strs.Filled(f.Name, f.Title, f.ID), " "))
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

// What in the name of a mark people set would break the line it is listed in
var markNameBreaks = regexp.MustCompile(`[^\w+'\-:]+`)

// The marks people set on a message as a line the agent reads after its text, each by its name with how many set it where more did, the
// first few of them and how many more. Empty for none
func marksOf(m posted) string {
	var marks []string
	for _, mark := range m.Reactions {
		name := strings.Trim(markNameBreaks.ReplaceAllString(mark.Name, ""), ":")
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
	if more := len(marks) - marksListed; more > 0 {
		marks = append(marks[:marksListed], "+"+strconv.Itoa(more)+" more")
	}
	return "[reactions: " + strings.Join(marks, " ") + "]"
}

// Whether the blocks of a message call the user outside what they quote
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

// What rich text blocks say, as lines where quotes, the items of lists and blocks of code are marked as Markdown marks them, and what
// table blocks hold, as rows of cells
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

// The elements of a section of rich text as text with Slack's marks
func inlined(elements []any) string {
	var out strings.Builder
	for _, element := range elements {
		out.WriteString(inline(object(element)))
	}
	return out.String()
}

// One element of a section of rich text as text with Slack's marks: a person, a channel, a group, a workspace or a call to everyone as
// Slack writes them, an emoji by its name, a date as its words, and a link as its words and its address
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

// What a table block holds, as rows of cells with bars between them, a long table cut with a line that says so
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

// The words of a cell of a table, every text inside it joined by spaces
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

// What previews of links and forwarded messages say: their own words and fields, and what they fall back to only where they say nothing
// else. A preview of a message of Slack itself is left out
func attachmentText(attachments []any) string {
	var lines []string
	for _, raw := range attachments {
		attachment := object(raw)
		if attachment == nil || truthy(attachment["is_msg_unfurl"]) {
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

// The text with the previews of the links of its message after it, and the messages it forwards: each with its title and address, what it
// says within a few hundred characters, the words of its blocks within what is left of the budget the previews share, and its footer. A
// preview of a message of Slack itself, and one the text holds already, is left out
func previewed(text string, attachments []any) string {
	budget := besideBudget
	var sections []string
	for _, raw := range attachments {
		attachment := object(raw)
		if attachment == nil || truthy(attachment["is_msg_unfurl"]) {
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
		if body = strings.TrimSpace(body); utf8.RuneCountInString(body) > previewLimit {
			body = strs.Head(body, previewLimit-3) + "..."
		}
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

// The line that says how many characters of a text were left out
func leftOut(characters int) string {
	return fmt.Sprintf(" [...%d more characters]", characters)
}

// The text within so many characters, a longer one cut with a line that says how many characters were left out, or that line alone where
// no more fits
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

// Keys of blocks kept as they are, and keys looked into, in what the agent is shown of blocks that are no text. Every other key is left out
var (
	blockScalars = map[string]bool{"type": true, "block_id": true, "action_id": true, "style": true, "dispatch_action": true, "optional": true,
		"multiple": true, "emoji": true}
	blockNested = map[string]bool{"text": true, "title": true, "description": true, "label": true, "placeholder": true, "accessory": true,
		"fields": true, "elements": true, "options": true, "option_groups": true, "confirm": true, "submit": true, "close": true, "hint": true}
)

// What of the blocks of a message is no rich text or table, such as the sections and buttons an app posts, as the JSON Slack sent of it
// with only what says what they show, within so many characters. Empty where every block is text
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

// The value with only the keys of blocks that say what they show, and nothing that holds nothing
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
			case blockScalars[key]:
				out[key] = item
			case blockNested[key]:
				if kept := pruned(item); !hollow(kept) {
					out[key] = kept
				}
			}
		}
		return out
	}
	return value
}

// Whether a value holds nothing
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

// The addresses the blocks lead to, each once, in the order they come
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

// What makes text of Slack read alike however it was written, for telling whether the blocks of a message say what its text says
var (
	slackLink   = regexp.MustCompile(`<([a-zA-Z][a-zA-Z0-9+.\-]*:[^>|]+)(?:\|([^>]+))?>`)
	slackDate   = regexp.MustCompile(`<!date\^([^>|]*)(?:\|([^>]*))?>`)
	permalinked = regexp.MustCompile(`https?://[^\s/]+/(archives/[A-Za-z0-9]+/p\d+)(?:\?[^\s)]*)?`)
	labelled    = regexp.MustCompile(`<([@#!][^>|]*)\|[^>]*>`)
	fencedCode  = regexp.MustCompile("(?s)\\n*```[ \\t]*\\n?(.*?)\\n?[ \\t]*```\\n*")
	inlineCode  = regexp.MustCompile("`([^`\\n]+)`")
	styled      = []*regexp.Regexp{regexp.MustCompile(`\*([^\n]+?)\*`), regexp.MustCompile(`_([^\n]+?)_`), regexp.MustCompile(`~([^\n]+?)~`)}
	spaced      = regexp.MustCompile(`\s+`)
)

// Text of Slack as it reads once its marks are gone: links as their words and addresses, dates as their words, a link to a message by
// the part of it that is the same in every workspace, names without what Slack shows for them, the app's own name dropped, code and
// bold, italic and struck text as their words, every run of spaces one space
func plainOf(text, self string) string {
	plain := slackLink.ReplaceAllStringFunc(unescape.Replace(text), func(link string) string {
		parts := slackLink.FindStringSubmatch(link)
		if parts[2] != "" && parts[2] != parts[1] {
			return parts[2] + " (" + parts[1] + ")"
		}
		return parts[1]
	})
	plain = slackDate.ReplaceAllStringFunc(plain, func(date string) string {
		parts := slackDate.FindStringSubmatch(date)
		if parts[2] != "" {
			return parts[2]
		}
		if fields := strings.Split(parts[1], "^"); len(fields) > 2 {
			return fields[2]
		}
		return ""
	})
	plain = labelled.ReplaceAllString(permalinked.ReplaceAllString(plain, "$1"), "<$1>")
	if self != "" {
		plain = strings.ReplaceAll(plain, "<@"+self+">", "")
	}
	plain = inlineCode.ReplaceAllString(fencedCode.ReplaceAllString(plain, "$1"), "$1")
	for {
		unstyled := plain
		for _, style := range styled {
			unstyled = style.ReplaceAllString(unstyled, "$1")
		}
		if unstyled == plain {
			break
		}
		plain = unstyled
	}
	return strings.TrimSpace(spaced.ReplaceAllString(plain, " "))
}

// What rich text and table blocks say that the text of their message does not, each element of rich text weighed by itself: a block of
// code against the blocks of code of the text, anything else against the whole text. Tables are never in the text
func fresh(blocks []any, primary, self string) string {
	whole := plainOf(primary, self)
	fenced := map[string]bool{}
	for _, block := range fencedCode.FindAllString(primary, -1) {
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
