package transport

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// preamble introduces the ACP tool-calling protocol at the start of each prompt.
var preamble = []string{
	"You are being used as the active ACP agent backend for icebath.",
	"Use ACP capabilities to complete tasks.",
	"IMPORTANT: If you take an action with a tool, you MUST output tool calls using <tool_call>{...}</tool_call> blocks with JSON exactly " +
		"in OpenAI function-call shape.",
	"If no tool is needed, answer normally.",
}

// contract describes the tool schema and XML-wrapped JSON call format.
const contract = "Available tools (OpenAI function schema). When using a tool, emit ONLY <tool_call>{...}</tool_call> with one JSON object " +
	"containing id/type/function{name,arguments}. arguments must be a JSON string."

// proceed closes the prompt with the continuation instruction.
const proceed = "Continue the conversation from the latest user request."

// shaped instructs the agent to reply with JSON matching the requested schema.
const shaped = "Answer with one JSON value and nothing else around it, matching this JSON schema:"

// speakers returns the transcript section label of a message role, or false for a role without one.
func speakers(role sessionsv1.Role) (string, bool) {
	switch role {
	case sessionsv1.Role_ROLE_SYSTEM:
		return "System", true
	case sessionsv1.Role_ROLE_USER:
		return "User", true
	case sessionsv1.Role_ROLE_ASSISTANT:
		return "Assistant", true
	case sessionsv1.Role_ROLE_TOOL:
		return "Tool", true
	}
	return "", false
}

// prompt builds a self-contained prompt with instructions, available tools, full transcript, and optional output schema.
func prompt(messages []*sessionsv1.Message, tools []map[string]any, format *provider.Format) (string, error) {
	sections := slices.Clone(preamble)
	var offered []map[string]any
	for _, tool := range tools {
		function, _ := tool["function"].(map[string]any)
		name, _ := function["name"].(string)
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		description, _ := function["description"].(string)
		parameters, _ := function["parameters"].(map[string]any)
		if parameters == nil {
			parameters = map[string]any{}
		}
		offered = append(offered, map[string]any{"name": name, "description": description, "parameters": parameters})
	}
	if len(offered) > 0 {
		listed, err := json.Marshal(offered)
		if err != nil {
			return "", err
		}
		sections = append(sections, contract+"\n"+string(listed))
	}
	var said []string
	for _, message := range messages {
		text := strings.TrimSpace(message.GetText())
		// Render historical tool calls using the same <tool_call> format.
		for _, call := range message.GetToolCalls() {
			written, err := json.Marshal(map[string]any{"id": call.GetId(), "type": "function",
				"function": map[string]any{"name": call.GetName(), "arguments": call.GetArguments()}})
			if err != nil {
				return "", err
			}
			text = strings.TrimSpace(text + "\n<tool_call>" + string(written) + "</tool_call>")
		}
		if text == "" {
			continue
		}
		speaker, ok := speakers(message.GetRole())
		if !ok {
			speaker = "Context"
		}
		if message.GetRole() == sessionsv1.Role_ROLE_TOOL && message.GetToolCallId() != "" {
			speaker = fmt.Sprintf("Tool (result of %s, call %s)", message.GetToolName(), message.GetToolCallId())
		}
		said = append(said, speaker+":\n"+text)
	}
	if len(said) > 0 {
		sections = append(sections, "Conversation transcript:\n\n"+strings.Join(said, "\n\n"))
	}
	if format != nil && format.Schema != nil {
		schema, err := json.Marshal(format.Schema)
		if err != nil {
			return "", err
		}
		sections = append(sections, shaped+"\n"+string(schema))
	}
	return strings.Join(append(sections, proceed), "\n\n"), nil
}

// Patterns matching tagged <tool_call> blocks and fallback bare OpenAI-shaped JSON call starts, compiled on first use.
var (
	tagged    = lazyRegexp(`(?s)<tool_call>\s*(\{.*?\})\s*</tool_call>`)
	bareStart = lazyRegexp(`\{\s*"id"\s*:\s*"[^"]+"`)
)

// opening marks the start of a tagged tool call so streaming can buffer it.
const opening = "<tool_call>"

// called parses a JSON tool call object, assigning a sequential ID if missing.
func called(written string, ordinal int) (*sessionsv1.ToolCall, bool) {
	var held struct {
		ID       any `json:"id"`
		Function struct {
			Name      any             `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal([]byte(written), &held) != nil {
		return nil, false
	}
	name, _ := held.Function.Name.(string)
	if name = strings.TrimSpace(name); name == "" {
		return nil, false
	}
	// Accept arguments either as a JSON-encoded string or as a raw JSON value.
	arguments := "{}"
	var text string
	switch {
	case json.Unmarshal(held.Function.Arguments, &text) == nil:
		if strings.TrimSpace(text) != "" {
			arguments = text
		}
	case len(held.Function.Arguments) > 0 && string(held.Function.Arguments) != "null":
		arguments = string(held.Function.Arguments)
	}
	if !json.Valid([]byte(arguments)) {
		arguments = transport.RepairArguments(arguments, name)
	}
	id, _ := held.ID.(string)
	if strings.TrimSpace(id) == "" {
		id = fmt.Sprintf("acp_call_%d", ordinal)
	}
	return &sessionsv1.ToolCall{Id: id, Name: name, Arguments: arguments}, true
}

// extract extracts tagged tool calls (or bare JSON calls if none are tagged) and returns the remaining text.
func extract(reply string) ([]*sessionsv1.ToolCall, string) {
	if strings.TrimSpace(reply) == "" {
		return nil, ""
	}
	var calls []*sessionsv1.ToolCall
	var cut [][2]int
	for _, match := range tagged().FindAllStringSubmatchIndex(reply, -1) {
		if call, ok := called(reply[match[2]:match[3]], len(calls)+1); ok {
			calls = append(calls, call)
		}
		cut = append(cut, [2]int{match[0], match[1]})
	}
	if len(calls) == 0 {
		lastEnd := 0
		for _, loc := range bareStart().FindAllStringIndex(reply, -1) {
			start := loc[0]
			if start < lastEnd {
				continue
			}
			decoder := json.NewDecoder(strings.NewReader(reply[start:]))
			var raw json.RawMessage
			if decoder.Decode(&raw) != nil {
				continue
			}
			var probe struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(raw, &probe) != nil || probe.Type != "function" {
				continue
			}
			end := start + int(decoder.InputOffset())
			if call, ok := called(string(raw), len(calls)+1); ok {
				calls = append(calls, call)
				cut = append(cut, [2]int{start, end})
				lastEnd = end
			}
		}
	}
	if len(cut) == 0 {
		return nil, strings.TrimSpace(reply)
	}
	slices.SortFunc(cut, func(a, b [2]int) int { return a[0] - b[0] })
	var kept []string
	at := 0
	for _, span := range cut {
		if span[0] > at {
			if part := strings.TrimSpace(reply[at:span[0]]); part != "" {
				kept = append(kept, part)
			}
		}
		at = max(at, span[1])
	}
	if part := strings.TrimSpace(reply[at:]); part != "" {
		kept = append(kept, part)
	}
	return calls, strings.Join(kept, "\n")
}

// shown returns the byte length safe to stream before any complete or partial <tool_call> tag.
func shown(reply string) int {
	if at := strings.Index(reply, opening); at >= 0 {
		return at
	}
	for held := min(len(opening)-1, len(reply)); held > 0; held-- {
		if strings.HasSuffix(reply, opening[:held]) {
			return len(reply) - held
		}
	}
	return len(reply)
}
