package transport

import (
	"maps"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Alternate merges adjacent user messages into one when facts enable FieldAlternation.
// Merged messages copy the first message's keys; untouched messages are shared.
func Alternate(messages []map[string]any, facts provider.Facts) []map[string]any {
	if remedy, ok := facts.Remedy(provider.FieldAlternation); !ok || remedy.Kind != provider.RemedyOn {
		return messages
	}
	return mergedUsers(messages)
}

// mergedUsers folds adjacent user messages together when their contents can merge.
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

// adjacentUsers reports whether body["messages"] contains adjacent user messages that can merge.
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

// mergedContent merges two message contents: strings join with a blank line, part slices
// concatenate, and text beside a part slice becomes a text part unless empty.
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

// listParts copies a content slice ([]any or []map[string]any) into a new []any.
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

// messageRows normalizes a messages list into []map[string]any, leaving non-map items nil.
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

// rowContent returns message["content"], or an empty string if absent.
func rowContent(message map[string]any) any {
	content, ok := message["content"]
	if !ok {
		return ""
	}
	return content
}
