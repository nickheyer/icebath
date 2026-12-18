package gateway

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// forwardsBudget caps the body characters of every forwarded or linked message in one post together, and quotedAtLeast is the
// shortest body checked against the user's own text: a few matching words do not prove the message already quotes the forward.
const (
	forwardsBudget = 8000
	quotedAtLeast  = 20
)

// quotedNote replaces a shared message body that the user's own text already quotes.
const quotedNote = "(content quoted in the message above)"

// forward reports whether attachment is a forwarded ("shared") message. Slack flags a forward with is_share; a pasted permalink
// unfurl never sets it.
func forward(attachment map[string]any) bool {
	return truthy(attachment["is_share"])
}

// linkedMessage reports whether attachment is the unfurl of another author's message from a pasted permalink. Slack sends the linked
// message's content even when the bot cannot read the source conversation, so it is the only copy the agent gets. An unfurl of one of
// the bot's own messages, or one Slack does not attribute, is an echo and stays skipped.
func linkedMessage(attachment map[string]any, own []string) bool {
	if forward(attachment) || !truthy(attachment["is_msg_unfurl"]) {
		return false
	}
	author := str(attachment["author_id"])
	return author != "" && !slices.Contains(own, author)
}

// withForwarded returns files followed by the files of forwarded messages in attachments, deduplicated by file ID (first copy wins).
func withForwarded(files []attached, attachments []any) []attached {
	out := slices.Clone(files)
	seen := map[string]bool{}
	for _, f := range files {
		if f.ID != "" {
			seen[f.ID] = true
		}
	}
	for _, raw := range attachments {
		attachment := object(raw)
		if attachment == nil || !forward(attachment) {
			continue
		}
		for _, item := range array(attachment["files"]) {
			held := object(item)
			if held == nil {
				continue
			}
			f := attachedOf(held)
			if f.ID != "" && seen[f.ID] {
				continue
			}
			if f.ID != "" {
				seen[f.ID] = true
			}
			out = append(out, f)
		}
	}
	return out
}

// attachedOf decodes a Slack file object nested inside an attachment.
func attachedOf(held map[string]any) attached {
	number := func(key string) int64 {
		value, _ := held[key].(float64)
		return int64(value)
	}
	return attached{ID: str(held["id"]), Name: str(held["name"]), Title: str(held["title"]), MIME: str(held["mimetype"]),
		Size: number("size"), URL: str(held["url_private_download"]), Private: str(held["url_private"]), SubType: str(held["subtype"]),
		Duration: number("duration_ms"), Access: str(held["file_access"])}
}

// oneLine flattens author and channel names, which their owners control, onto one line without brackets.
func oneLine(value string) string {
	return strings.TrimSpace(fileNameBreaks().ReplaceAllString(value, " "))
}

// forwardBlocks returns the original message's Block Kit blocks, preferring message_blocks over the attachment's own blocks.
func forwardBlocks(attachment map[string]any) []any {
	var blocks []any
	for _, raw := range array(attachment["message_blocks"]) {
		message := object(object(raw)["message"])
		for _, block := range array(message["blocks"]) {
			if object(block) != nil {
				blocks = append(blocks, block)
			}
		}
	}
	if len(blocks) == 0 {
		for _, block := range array(attachment["blocks"]) {
			if object(block) != nil {
				blocks = append(blocks, block)
			}
		}
	}
	return blocks
}

// forwardBlockText returns one block's text: section, header and context blocks carry an app post's body, and rich text and tables go
// through blockText.
func forwardBlockText(raw any) string {
	block := object(raw)
	switch str(block["type"]) {
	case "section", "header", "context":
	default:
		return strings.TrimSpace(blockText([]any{raw}))
	}
	items := append([]any{block["text"]}, array(block["fields"])...)
	items = append(items, array(block["elements"])...)
	var lines []string
	for _, item := range items {
		if text := strings.TrimSpace(str(object(item)["text"])); text != "" {
			lines = append(lines, text)
		}
	}
	return strings.Join(lines, "\n")
}

// forwardBody returns the original message's content: its blocks in order, else its text, else Slack's own fallback rendering.
func forwardBody(attachment map[string]any) string {
	var lines []string
	for _, block := range forwardBlocks(attachment) {
		if text := forwardBlockText(block); text != "" {
			lines = append(lines, text)
		}
	}
	if body := strings.Join(lines, "\n"); body != "" {
		return body
	}
	if body := strings.TrimSpace(unescape().Replace(str(attachment["text"]))); body != "" {
		return body
	}
	return strings.TrimSpace(str(attachment["fallback"]))
}

// forwardFiles lists the shared message's files, marking the ones Slack gave no download address for.
func forwardFiles(attachment map[string]any) string {
	var marks []string
	for _, item := range array(attachment["files"]) {
		held := object(item)
		if held == nil {
			continue
		}
		f := attachedOf(held)
		mark := fileMark(f)
		if f.URL == "" && f.Private == "" && f.Access != "check_file_info" {
			mark += " (not downloadable)"
		}
		marks = append(marks, mark)
	}
	if len(marks) == 0 {
		return ""
	}
	return "Files: " + strings.Join(marks, " ")
}

// forwardSection renders one shared message as the agent reads it: who and where it came from, the permalink, the content capped at
// limit characters, and its files. When Slack sent no readable content, an explicit marker keeps the forward from disappearing.
func forwardSection(attachment map[string]any, limit int, body string) string {
	who := oneLine(strings.TrimSpace(str(attachment["author_name"])))
	if who == "" {
		who = oneLine(str(attachment["author_subname"]))
	}
	if who == "" {
		who = oneLine(str(attachment["author_id"]))
	}
	header := "Linked Slack message"
	if forward(attachment) {
		header = "Forwarded Slack message"
	}
	if who != "" {
		header += " from " + who
	}
	if channel := oneLine(str(attachment["channel_name"])); channel != "" {
		header += " in #" + channel
	}
	link := oneLine(str(attachment["from_url"]))
	files := forwardFiles(attachment)
	if body == "" && files == "" {
		if link != "" {
			return "[" + header + " is present but its content is not available: " + link + "]"
		}
		return "[" + header + " is present but its content is not available]"
	}
	lines := []string{"[" + header + "]"}
	if link != "" {
		lines = append(lines, "Link: "+link)
	}
	if body != "" {
		lines = append(lines, elided(body, max(limit, 0)))
	}
	if files != "" {
		lines = append(lines, files)
	}
	return strings.Join(append(lines, "[End of forwarded message]"), "\n")
}

// messageRefs returns the ways a shared message is named: its permalink without the query, and its channel and timestamp.
func messageRefs(attachment map[string]any) []string {
	var refs []string
	if link, _, _ := strings.Cut(str(attachment["from_url"]), "?"); link != "" {
		refs = append(refs, link)
	}
	if channel, ts := str(attachment["channel_id"]), str(attachment["ts"]); channel != "" && ts != "" {
		refs = append(refs, channel+"/"+ts)
	}
	return refs
}

// sharedSections renders every forward and linked message in attachments under one body budget. A linked message that the same post
// also forwards renders once, as the forward, which carries its files too. A body already quoted in seen keeps its source line and
// files but is not repeated.
func sharedSections(attachments []any, own []string, seen string) []string {
	var forwards, linked []map[string]any
	for _, raw := range attachments {
		attachment := object(raw)
		switch {
		case attachment == nil:
		case forward(attachment):
			forwards = append(forwards, attachment)
		case linkedMessage(attachment, own):
			linked = append(linked, attachment)
		}
	}
	budget, flat := forwardsBudget, strings.Join(strings.Fields(seen), " ")
	refs := map[string]bool{}
	var sections []string
	for _, attachment := range append(forwards, linked...) {
		named := messageRefs(attachment)
		if forward(attachment) {
			for _, ref := range named {
				refs[ref] = true
			}
		} else if slices.ContainsFunc(named, func(ref string) bool { return refs[ref] }) {
			continue
		}
		body := forwardBody(attachment)
		if utf8.RuneCountInString(body) >= quotedAtLeast && strings.Contains(flat, strings.Join(strings.Fields(body), " ")) {
			body = quotedNote
		}
		sections = append(sections, forwardSection(attachment, budget, body))
		budget = max(budget-utf8.RuneCountInString(body), 0)
	}
	return sections
}

// withShared appends every forward and linked message in attachments to text, keeping the user's own words first.
func withShared(text string, attachments []any, own []string) string {
	sections := sharedSections(attachments, own, text)
	if len(sections) == 0 {
		return text
	}
	return strings.TrimSpace(strings.TrimSpace(text) + "\n\n" + strings.Join(sections, "\n\n"))
}
