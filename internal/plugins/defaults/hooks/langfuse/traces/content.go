package traces

import (
	"cmp"
	"maps"
	"strings"
	"unicode/utf8"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// keptMessages is the maximum number of non-system messages retained in generation input.
const keptMessages = 12

// content wraps session-originated data subject to capture-mode redaction and truncation.
type content struct {
	value any
}

// structured marks a string that may contain JSON to parse when walking.
type structured string

// toolOutput pairs a tool result with its tool name and arguments for output formatting.
type toolOutput struct {
	name   string
	args   map[string]any
	result string
}

// media stores raw image or video bytes until replaced by an upload reference or metadata summary.
type media struct {
	mime string
	data []byte
}

// roleOf returns the lowercase role name for a session message.
func roleOf(m *sessionsv1.Message) string {
	return strings.TrimPrefix(strings.ToLower(m.GetRole().String()), "role_")
}

// message converts a protobuf session message into a generation input entry.
func message(m *sessionsv1.Message) map[string]any {
	role := roleOf(m)
	row := map[string]any{"role": role}
	text := cmp.Or(m.GetSent(), m.GetText())
	var said any = content{text}
	if role == "tool" {
		said = content{structured(text)}
	}
	if items := m.GetMedia(); len(items) > 0 {
		parts := []any{}
		if text != "" {
			parts = append(parts, map[string]any{"type": "text", "text": said})
		}
		for _, item := range items {
			kind := "image"
			if strings.HasPrefix(item.GetMimeType(), "video/") {
				kind = "video"
			}
			parts = append(parts, map[string]any{"type": kind, "media_type": item.GetMimeType(), "data": &media{mime: item.GetMimeType(),
				data: item.GetData()}})
		}
		said = parts
	}
	row["content"] = said
	if m.GetReasoning() != "" {
		row["reasoning"] = content{m.GetReasoning()}
	}
	if calls := m.GetToolCalls(); len(calls) > 0 {
		listed := make([]any, len(calls))
		for i, call := range calls {
			listed[i] = map[string]any{"id": call.GetId(), "type": "function", "function": map[string]any{"name": call.GetName(),
				"arguments": content{structured(call.GetArguments())}}}
		}
		row["tool_calls"] = listed
	}
	if m.GetToolCallId() != "" {
		row["tool_call_id"] = m.GetToolCallId()
	}
	if m.GetToolName() != "" {
		row["name"] = m.GetToolName()
	}
	return row
}

// plain wraps content fields in a raw message map as redactable session content.
func plain(m map[string]any) map[string]any {
	row := map[string]any{}
	for key, value := range m {
		switch key {
		case "content":
			if text, ok := value.(string); ok && m["role"] == "tool" {
				value = structured(text)
			}
			row[key] = content{value}
		case "reasoning":
			row[key] = content{value}
		case "tool_calls":
			row[key] = content{value}
		default:
			row[key] = value
		}
	}
	return row
}

// conversation builds a generation input slice with the system prompt followed by the latest non-system messages.
func conversation(sent []*sessionsv1.Message, written []map[string]any, system string) []any {
	var head, rest []any
	if len(sent) > 0 {
		for _, m := range sent {
			if m.GetRole() == sessionsv1.Role_ROLE_SYSTEM {
				if head == nil {
					head = []any{message(m)}
				}
				continue
			}
			rest = append(rest, message(m))
		}
	} else {
		for _, m := range written {
			if m["role"] == "system" {
				if head == nil {
					head = []any{plain(m)}
				}
				continue
			}
			rest = append(rest, plain(m))
		}
	}
	if head == nil && strings.TrimSpace(system) != "" {
		head = []any{map[string]any{"role": "system", "content": content{system}}}
	}
	if len(rest) > keptMessages {
		rest = rest[len(rest)-keptMessages:]
	}
	return append(head, rest...)
}

// systemChars returns the rune count of a leading system prompt, or 0 if absent.
func systemChars(input []any) int {
	if len(input) == 0 {
		return 0
	}
	first, ok := input[0].(map[string]any)
	if !ok || first["role"] != "system" {
		return 0
	}
	if said, ok := first["content"].(content); ok {
		if text, ok := said.value.(string); ok {
			return utf8.RuneCountInString(text)
		}
	}
	return 0
}

// toolCalls extracts OpenAI-formatted tool call entries from an assistant message map.
func toolCalls(assistant map[string]any) []map[string]any {
	listed, _ := assistant["tool_calls"].([]any)
	out := make([]map[string]any, 0, len(listed))
	for _, item := range listed {
		call, ok := item.(map[string]any)
		if !ok {
			continue
		}
		function, _ := call["function"].(map[string]any)
		name, _ := function["name"].(string)
		arguments, _ := function["arguments"].(string)
		kind, _ := call["type"].(string)
		args := content{structured(arguments)}
		out = append(out, map[string]any{"id": call["id"], "type": cmp.Or(kind, "function"), "name": name, "arguments": args,
			"function": map[string]any{"name": name, "arguments": args}})
	}
	return out
}

// clone duplicates a tool call entry so later output attachment does not mutate the generation copy.
func clone(call map[string]any) map[string]any {
	out := maps.Clone(call)
	if function, ok := call["function"].(map[string]any); ok {
		out["function"] = maps.Clone(function)
	}
	return out
}

// reply formats an assistant response, reasoning, and tool calls for generation output.
func reply(assistant map[string]any, calls []map[string]any) map[string]any {
	listed := make([]any, len(calls))
	for i, call := range calls {
		listed[i] = call
	}
	out := map[string]any{"content": content{assistant["content"]}, "reasoning": nil, "tool_calls": listed}
	for _, key := range []string{"reasoning", "reasoning_content", "reasoning_details"} {
		if value, ok := assistant[key]; ok && value != nil && value != "" {
			out["reasoning"] = content{value}
			break
		}
	}
	return out
}

// assistantOf extracts the assistant_message map from a helper response body.
func assistantOf(body any) (map[string]any, bool) {
	view, ok := body.(map[string]any)
	if !ok {
		return nil, false
	}
	assistant, ok := view["assistant_message"].(map[string]any)
	return assistant, ok
}

// parameters merges request parameters with api_mode and provider metadata.
func parameters(given map[string]any, mode, provider string) map[string]any {
	out := map[string]any{"api_mode": mode, "provider": provider}
	for key, value := range given {
		out[key] = value
	}
	return out
}
