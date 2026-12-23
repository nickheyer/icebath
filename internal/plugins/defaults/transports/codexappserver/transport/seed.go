package transport

import (
	"strings"
	"unicode/utf8"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Character budgets for seeding prior conversation context and truncating tool results in new Codex threads.
const (
	seedChars   = 32_000
	seedResults = 400
)

// Preamble introducing prior session history when starting a fresh Codex thread.
const seedHeader = "Earlier conversation history from this icebath session (treat as prior context for this new thread):"

// seed formats prior session messages into a bounded summary for initializing a fresh Codex thread.
func seed(messages []*sessionsv1.Message) string {
	var rendered []string
	for _, message := range before(messages) {
		if row := seedRow(message); row != "" {
			rendered = append(rendered, row)
		}
	}
	if len(rendered) == 0 {
		return ""
	}
	body := strings.Join(rendered, "\n\n")
	if utf8.RuneCountInString(body) > seedChars {
		runes := []rune(body)
		body = "[earlier messages left out]\n\n" + string(runes[len(runes)-seedChars:])
	}
	return seedHeader + "\n\n" + body
}

// seedRow formats a single session message for inclusion in seed history.
func seedRow(message *sessionsv1.Message) string {
	text := strings.TrimSpace(message.GetText())
	switch message.GetRole() {
	case sessionsv1.Role_ROLE_USER:
		if text != "" {
			return "[USER]\n" + text
		}
	case sessionsv1.Role_ROLE_ASSISTANT:
		var lines []string
		if text != "" {
			lines = append(lines, "[ASSISTANT]\n"+text)
		}
		var names []string
		for _, call := range message.GetToolCalls() {
			names = append(names, call.GetName())
		}
		if len(names) > 0 {
			lines = append(lines, "[ASSISTANT called tools: "+strings.Join(names, ", ")+"]")
		}
		return strings.Join(lines, "\n")
	case sessionsv1.Role_ROLE_TOOL:
		if text != "" {
			return "[TOOL RESULT]\n" + strs.Fit(text, seedResults, " ... [cut]")
		}
	}
	return ""
}

// before returns non-system messages prior to the current request input.
func before(messages []*sessionsv1.Message) []*sessionsv1.Message {
	last := -1
	for i, message := range messages {
		if role := message.GetRole(); role == sessionsv1.Role_ROLE_ASSISTANT || role == sessionsv1.Role_ROLE_TOOL {
			last = i
		}
	}
	var out []*sessionsv1.Message
	for _, message := range messages[:last+1] {
		if message.GetRole() != sessionsv1.Role_ROLE_SYSTEM {
			out = append(out, message)
		}
	}
	return out
}

// input extracts trailing user message texts and attached media after the last assistant or tool message.
func input(messages []*sessionsv1.Message) ([]string, []*sessionsv1.Media) {
	last := -1
	for i, message := range messages {
		if role := message.GetRole(); role == sessionsv1.Role_ROLE_ASSISTANT || role == sessionsv1.Role_ROLE_TOOL {
			last = i
		}
	}
	var texts []string
	var media []*sessionsv1.Media
	for _, message := range messages[last+1:] {
		if message.GetRole() != sessionsv1.Role_ROLE_USER {
			continue
		}
		if text := strings.TrimSpace(message.GetText()); text != "" {
			texts = append(texts, text)
		}
		media = append(media, message.GetMedia()...)
	}
	return texts, media
}

// results indexes tool result messages trailing the latest assistant message by tool call ID.
func results(messages []*sessionsv1.Message) map[string]*sessionsv1.Message {
	last := -1
	for i, message := range messages {
		if message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			last = i
		}
	}
	out := map[string]*sessionsv1.Message{}
	for _, message := range messages[last+1:] {
		if message.GetRole() == sessionsv1.Role_ROLE_TOOL && message.GetToolCallId() != "" {
			out[message.GetToolCallId()] = message
		}
	}
	return out
}

// instructions concatenates leading system messages for the thread developerInstructions field.
func instructions(messages []*sessionsv1.Message) string {
	var parts []string
	for _, message := range messages {
		if message.GetRole() != sessionsv1.Role_ROLE_SYSTEM {
			break
		}
		if text := strings.TrimSpace(message.GetText()); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}
