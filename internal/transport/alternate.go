package transport

import (
	"maps"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Alternate returns the messages with every run of adjacent user messages merged into one, once a refusal taught that the model's template
// takes no two user messages in a row. Without that lesson, and when no two user messages merge, it returns the messages given. A merged
// message is a new map with the keys of the first message of its run; every other message is shared.
func Alternate(messages []map[string]any, facts provider.Facts) []map[string]any {
	if remedy, ok := facts.Remedy(provider.FieldAlternation); !ok || remedy.Kind != provider.RemedyOn {
		return messages
	}
	return mergedUsers(messages)
}

// mergedUsers returns the messages with each user message folded into the user message before it when their contents merge, or the
// messages given when nothing merged.
func mergedUsers(messages []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(messages))
	changed := false
	for _, message := range messages {
		if last := len(out) - 1; last >= 0 && userRow(out[last]) && userRow(message) {
			if content, ok := mergedContent(rowContent(out[last]), rowContent(message)); ok {
				merged := maps.Clone(out[last])
				merged["content"] = content
				out[last] = merged
				changed = true
				continue
			}
		}
		out = append(out, message)
	}
	if !changed {
		return messages
	}
	return out
}

// adjacentUsers reports whether the body's messages hold two user messages in a row whose contents merge into one.
func adjacentUsers(body map[string]any) bool {
	rows := messageRows(body["messages"])
	for i := 1; i < len(rows); i++ {
		if !userRow(rows[i-1]) || !userRow(rows[i]) {
			continue
		}
		if _, ok := mergedContent(rowContent(rows[i-1]), rowContent(rows[i])); ok {
			return true
		}
	}
	return false
}

// mergedContent returns the content of two messages sent as one: two texts joined by a blank line when both have text, two part lists one
// after the other, and a text beside a part list as a text part on that side of it, left out when the text is empty. ok is false for any
// other pair of shapes, which stay apart.
func mergedContent(first, second any) (any, bool) {
	firstText, firstIsText := first.(string)
	secondText, secondIsText := second.(string)
	firstParts, firstIsList := listParts(first)
	secondParts, secondIsList := listParts(second)
	switch {
	case firstIsText && secondIsText:
		if firstText != "" && secondText != "" {
			return firstText + "\n\n" + secondText, true
		}
		return firstText + secondText, true
	case firstIsList && secondIsList:
		return append(firstParts, secondParts...), true
	case firstIsList && secondIsText:
		if secondText != "" {
			firstParts = append(firstParts, map[string]any{"type": "text", "text": secondText})
		}
		return firstParts, true
	case firstIsText && secondIsList:
		if firstText == "" {
			return secondParts, true
		}
		return append([]any{map[string]any{"type": "text", "text": firstText}}, secondParts...), true
	}
	return nil, false
}

// listParts returns a new list of the parts of a content list, in either shape a wire builds one. ok is false for content that is no list.
func listParts(content any) ([]any, bool) {
	switch typed := content.(type) {
	case []any:
		return append(make([]any, 0, len(typed)), typed...), true
	case []map[string]any:
		out := make([]any, 0, len(typed))
		for _, part := range typed {
			out = append(out, part)
		}
		return out, true
	}
	return nil, false
}

// messageRows returns the messages of a body's list, in either shape a wire builds it; an item that is no message is a nil map in its place.
func messageRows(list any) []map[string]any {
	switch typed := list.(type) {
	case []map[string]any:
		return typed
	case []any:
		out := make([]map[string]any, len(typed))
		for i, item := range typed {
			out[i], _ = item.(map[string]any)
		}
		return out
	}
	return nil
}

// userRow reports whether a message is a user message.
func userRow(message map[string]any) bool {
	role, _ := message["role"].(string)
	return role == "user"
}

// rowContent returns a message's content, the empty text when the message has none.
func rowContent(message map[string]any) any {
	content, ok := message["content"]
	if !ok {
		return ""
	}
	return content
}
