package transport

import (
	"maps"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Roles rewrites or folds message roles rejected by the model according to learned remedies in facts:
// RemedyValue renames the role, while RemedyDrop prepends the message text to the first user message.
func Roles(messages []map[string]any, facts provider.Facts) []map[string]any {
	var folded []string
	out := make([]map[string]any, 0, len(messages))
	for _, message := range messages {
		role, _ := message["role"].(string)
		remedy, ok := facts.Remedy(provider.RoleField(role))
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
		if !userRow(message) {
			continue
		}
		changed := maps.Clone(message)
		changed["content"] = lead
		if content, ok := mergedContent(lead, rowContent(message)); ok {
			changed["content"] = content
		}
		out[i] = changed
		return out
	}
	return append([]map[string]any{{"role": "user", "content": lead}}, out...)
}

// messageText extracts plain text from a string or content-part slice.
func messageText(content any) string {
	if text, ok := content.(string); ok {
		return text
	}
	parts, _ := listParts(content)
	var texts []string
	for _, part := range parts {
		if item, ok := part.(map[string]any); ok {
			if text, ok := item["text"].(string); ok {
				texts = append(texts, text)
			}
		}
	}
	return strings.Join(texts, "\n")
}
