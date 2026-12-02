package traces

import (
	"cmp"
	"maps"
	"strings"
	"unicode/utf8"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Messages of a request a generation's input keeps after its system prompt, the newest, as alpha kept them
const keptMessages = 12

// What a session said, which capture masks, cuts or leaves out as the profile asks before it leaves: a value held as it came
type content struct {
	value any
}

// Text that may hold JSON, such as a tool's arguments or result, read as the value it holds when it does
type structured string

// The result of a tool call, with what it was called with, which capture reads as the result of that tool: JSON read as such, a file read
// shown as the lines of its start and end
type toolOutput struct {
	name   string
	args   map[string]any
	result string
}

// An image or a video a message carries, kept as it came until the service writes it, when it goes up to Langfuse's media or is said by
// its kind and size
type media struct {
	mime string
	data []byte
}

// Role of a message as the hooks write it, such as user, assistant or tool
func roleOf(m *sessionsv1.Message) string {
	return strings.TrimPrefix(strings.ToLower(m.GetRole().String()), "role_")
}

// One message as a generation's input shows it: its role and what it says, the images and videos it carries as parts beside its text, the
// tool calls of an answer and the call a result is of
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

// One message the hooks wrote as plain data, its text and the arguments and results it holds marked as what a session said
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

// The messages of a request as a generation's input reads them: the system prompt first, from the messages or as the request gives it
// apart, then the newest of the rest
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

// Characters of the system prompt a generation's input starts with, zero for none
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

// The tool calls of an assistant's message as the hooks wrote it, each as Langfuse reads one: its id, kind and name, and its arguments, at
// the top and under function as the OpenAI form has them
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

// Copy of a tool call, its function copied too, so the result laid on the turn's copy is not laid on the generation's
func clone(call map[string]any) map[string]any {
	out := maps.Clone(call)
	if function, ok := call["function"].(map[string]any); ok {
		out["function"] = maps.Clone(function)
	}
	return out
}

// The reply of a model call as a generation's output shows it: its text, its reasoning and the tool calls it made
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

// The assistant's message of a reply as the hooks view it, false when the view holds none
func assistantOf(body any) (map[string]any, bool) {
	view, ok := body.(map[string]any)
	if !ok {
		return nil, false
	}
	assistant, ok := view["assistant_message"].(map[string]any)
	return assistant, ok
}

// What a model call was asked with: the request format and the provider, as alpha named them, and every setting of the request the hooks
// name, such as the temperature, the most tokens and the reasoning effort
func parameters(given map[string]any, mode, provider string) map[string]any {
	out := map[string]any{"api_mode": mode, "provider": provider}
	for key, value := range given {
		out[key] = value
	}
	return out
}
