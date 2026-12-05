package transport

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// What every prompt to a program opens with: the program answers as a model does, and names the tools it wants called in a form
// icebath reads back out of what it writes
var preamble = []string{
	"You are being used as the active ACP agent backend for icebath.",
	"Use ACP capabilities to complete tasks.",
	"IMPORTANT: If you take an action with a tool, you MUST output tool calls using <tool_call>{...}</tool_call> blocks with JSON exactly " +
		"in OpenAI function-call shape.",
	"If no tool is needed, answer normally.",
}

// How a program is told to write the calls of the tools it is offered
const contract = "Available tools (OpenAI function schema). When using a tool, emit ONLY <tool_call>{...}</tool_call> with one JSON object " +
	"containing id/type/function{name,arguments}. arguments must be a JSON string."

// What a program is asked last
const proceed = "Continue the conversation from the latest user request."

// How a program is told the shape its answer must take, for a request that names one
const shaped = "Answer with one JSON value and nothing else around it, matching this JSON schema:"

// Who wrote a message, as the transcript of a prompt heads it
var speakers = map[sessionsv1.Role]string{sessionsv1.Role_ROLE_SYSTEM: "System", sessionsv1.Role_ROLE_USER: "User",
	sessionsv1.Role_ROLE_ASSISTANT: "Assistant", sessionsv1.Role_ROLE_TOOL: "Tool"}

// prompt builds the single prompt sent to a program for a request: answer instructions, the available tools, the full conversation so
// far, the required answer format when the request sets a format, and an instruction to continue from there. A program does not keep
// any state between requests, so each prompt contains the full conversation.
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
		// The calls the agent made and the results they came to are part of what was said, each as the program is to write and read them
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
		speaker, ok := speakers[message.GetRole()]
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

// A call a program wrote between its tags, and one it wrote bare the way the OpenAI API shapes calls
var (
	tagged = regexp.MustCompile(`(?s)<tool_call>\s*(\{.*?\})\s*</tool_call>`)
	bare   = regexp.MustCompile(`(?s)\{\s*"id"\s*:\s*"[^"]+"\s*,\s*"type"\s*:\s*"function"\s*,\s*"function"\s*:\s*\{.*?\}\s*\}`)
)

// Start of a call a program writes between tags, which a reply being streamed holds back from
const opening = "<tool_call>"

// The call one piece of a reply holds, false for a piece that names no tool. A call with no id of its own is numbered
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
	// Arguments come as text that holds JSON, or as the JSON itself
	arguments := "{}"
	var text string
	switch {
	case json.Unmarshal(held.Function.Arguments, &text) == nil:
		arguments = text
	case len(held.Function.Arguments) > 0 && string(held.Function.Arguments) != "null":
		arguments = string(held.Function.Arguments)
	}
	id, _ := held.ID.(string)
	if strings.TrimSpace(id) == "" {
		id = fmt.Sprintf("acp_call_%d", ordinal)
	}
	return &sessionsv1.ToolCall{Id: id, Name: name, Arguments: arguments}, true
}

// The calls a reply asks for and the reply without them: calls between tags first, and bare ones only when it holds none between tags
func extract(reply string) ([]*sessionsv1.ToolCall, string) {
	if strings.TrimSpace(reply) == "" {
		return nil, ""
	}
	var calls []*sessionsv1.ToolCall
	var cut [][2]int
	for _, pattern := range []struct {
		found *regexp.Regexp
		group int
	}{{tagged, 1}, {bare, 0}} {
		for _, match := range pattern.found.FindAllStringSubmatchIndex(reply, -1) {
			if call, ok := called(reply[match[2*pattern.group]:match[2*pattern.group+1]], len(calls)+1); ok {
				calls = append(calls, call)
			}
			cut = append(cut, [2]int{match[0], match[1]})
		}
		if len(calls) > 0 {
			break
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

// How much of a reply being written can be shown now: all of it up to where a call starts, or could be starting, since calls are for
// icebath to run and never for the user to read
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
