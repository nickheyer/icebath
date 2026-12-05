package transport

import (
	"maps"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Roles returns the messages with the role of each one the provider refused for the model changed the way the refusal taught: sent under
// the role the refusal named, or, with the role refused outright, its text put at the start of the first user message. Messages with roles
// nothing refused stay as they are.
func Roles(messages []map[string]any, facts provider.Facts) []map[string]any {
	var folded []string
	out := make([]map[string]any, 0, len(messages))
	for _, message := range messages {
		role, _ := message["role"].(string)
		remedy, ok := facts.Remedy(RoleField(role))
		switch {
		case !ok || role == "":
			out = append(out, message)
		case remedy.Kind == provider.RemedyValue:
			if other, _ := remedy.Value.(string); other != "" && other != role {
				changed := maps.Clone(message)
				changed["role"] = other
				out = append(out, changed)
				continue
			}
			out = append(out, message)
		case remedy.Kind == provider.RemedyDrop:
			if text := messageText(message["content"]); strings.TrimSpace(text) != "" {
				folded = append(folded, text)
			}
		default:
			out = append(out, message)
		}
	}
	if len(folded) == 0 {
		return out
	}
	lead := strings.Join(folded, "\n\n")
	for i, message := range out {
		if message["role"] != "user" {
			continue
		}
		changed := maps.Clone(message)
		switch content := message["content"].(type) {
		case string:
			changed["content"] = lead + "\n\n" + content
		case []any:
			changed["content"] = append([]any{map[string]any{"type": "text", "text": lead}}, content...)
		default:
			changed["content"] = lead
		}
		out[i] = changed
		return out
	}
	return append([]map[string]any{{"role": "user", "content": lead}}, out...)
}

// messageText returns the text of a message's content: the text itself, or its text parts joined.
func messageText(content any) string {
	switch typed := content.(type) {
	case string:
		return typed
	case []any:
		var parts []string
		for _, part := range typed {
			if item, ok := part.(map[string]any); ok {
				if text, ok := item["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}
