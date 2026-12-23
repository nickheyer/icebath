package export

import (
	"cmp"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// trajectoryPrompt is the ShareGPT system prompt template; {tools} is replaced with serialized tool definitions.
const trajectoryPrompt = "You are a function calling AI model. You are provided with function signatures within <tools> </tools> XML tags. " +
	"You may call one or more functions to assist with the user query. If available tools are not relevant in assisting " +
	"with user query, just respond in natural conversational language. Don't make assumptions about what values to plug " +
	"into functions. After calling & executing the functions, you will be provided with function results within " +
	"<tool_response> </tool_response> XML tags. Here are the available tools:\n" +
	"<tools>\n{tools}\n</tools>\n" +
	"For each function call return a JSON object, with the following pydantic model json schema for each:\n" +
	"{'title': 'FunctionCall', 'type': 'object', 'properties': {'name': {'title': 'Name', 'type': 'string'}, " +
	"'arguments': {'title': 'Arguments', 'type': 'object'}}, 'required': ['name', 'arguments']}\n" +
	"Each function call should be enclosed within <tool_call> </tool_call> XML tags.\n" +
	"Example:\n<tool_call>\n{'name': <function-name>,'arguments': <args-dict>}\n</tool_call>"

// Reasoning scratchpad tags converted to <think> tags in trajectory exports.
const (
	scratchpadOpen  = "<REASONING_SCRATCHPAD>"
	scratchpadClose = "</REASONING_SCRATCHPAD>"
)

// ShareGPT turn speaker identifiers.
const (
	TurnSystem = "system"
	TurnHuman  = "human"
	TurnGPT    = "gpt"
	TurnTool   = "tool"
)

// Scratchpad converts reasoning scratchpad tags in text to <think>...</think> tags.
func Scratchpad(text string) string {
	if !strings.Contains(text, scratchpadOpen) {
		return text
	}
	return strings.ReplaceAll(strings.ReplaceAll(text, scratchpadOpen, "<think>"), scratchpadClose, "</think>")
}

// Tools builds provider-format tool definitions for the tools offered in t using session settings.
func Tools(registry *tools.Registry, cfg *config.Config, t *sessionsv1.Transcript) []map[string]any {
	if registry == nil || cfg == nil || len(t.GetTools()) == 0 {
		return nil
	}
	var defs []tools.Def
	for _, name := range t.GetTools() {
		if def, ok := registry.Def(name); ok {
			defs = append(defs, def)
		}
	}
	if len(defs) == 0 {
		return nil
	}
	return tools.Definitions(defs, &tools.Env{Config: sessions.Settings(cfg, t.GetSession()), Cwd: t.GetSession().GetDirectory()})
}

// toolList serializes tool definitions as a compact JSON array for the system turn.
func toolList(definitions []map[string]any) string {
	if len(definitions) == 0 {
		return "[]"
	}
	list := make([]any, 0, len(definitions))
	for _, definition := range definitions {
		function, ok := definition["function"].(map[string]any)
		if !ok {
			function = definition
		}
		name, ok := function["name"]
		if !ok {
			continue
		}
		description, ok := function["description"]
		if !ok {
			description = ""
		}
		parameters, ok := function["parameters"]
		if !ok {
			parameters = map[string]any{}
		}
		list = append(list, jsonx.NewObject("name", name, "description", description, "parameters", parameters, "required", nil))
	}
	data, err := jsonx.Encode(list)
	if err != nil {
		return "[]"
	}
	return string(data)
}

// trajectoryMessages returns non-removed, non-summary, non-system messages in chronological order.
func trajectoryMessages(t *sessionsv1.Transcript) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for _, m := range t.GetMessages() {
		if m.GetRemoved() || m.GetSummary() || m.GetRole() == sessionsv1.Role_ROLE_SYSTEM {
			continue
		}
		out = append(out, m)
	}
	return out
}

// sentText returns the sent API text for m, falling back to display text.
func sentText(m *sessionsv1.Message) string {
	return cmp.Or(m.GetSent(), m.GetText())
}

// turn builds a single ShareGPT conversation turn object.
func turn(from string, value any) *jsonx.Object {
	return jsonx.NewObject("from", from, "value", value)
}

// Trajectory converts t and its tool definitions into ShareGPT turns with <think>, <tool_call>, and <tool_response> tags.
func Trajectory(t *sessionsv1.Transcript, definitions []map[string]any) ([]any, error) {
	out := []any{turn(TurnSystem, strings.Replace(trajectoryPrompt, "{tools}", toolList(definitions), 1))}
	messages := trajectoryMessages(t)
	for i := 0; i < len(messages); i++ {
		m := messages[i]
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			out = append(out, turn(TurnHuman, humanValue(m)))
		case sessionsv1.Role_ROLE_ASSISTANT:
			if len(m.GetToolCalls()) == 0 {
				out = append(out, turn(TurnGPT, strings.TrimSpace(withThink(reasoningBlock(m)+Scratchpad(sentText(m))))))
				continue
			}
			value, err := callTurn(m)
			if err != nil {
				return nil, err
			}
			out = append(out, turn(TurnGPT, value))
			responses, next, err := toolResponses(m, messages, i+1)
			if err != nil {
				return nil, err
			}
			if len(responses) > 0 {
				out = append(out, turn(TurnTool, strings.Join(responses, "\n")))
				i = next - 1
			}
		}
	}
	return out, nil
}

// humanValue formats a user message as plain text or multipart content with [screenshot] placeholders.
func humanValue(m *sessionsv1.Message) any {
	text := sentText(m)
	if len(m.GetMedia()) == 0 {
		return text
	}
	var parts []any
	if text != "" {
		parts = append(parts, map[string]any{"type": "text", "text": text})
	}
	for range m.GetMedia() {
		parts = append(parts, map[string]any{"type": "text", "text": "[screenshot]"})
	}
	return parts
}

// reasoningBlock wraps m's reasoning in <think> tags, or returns "" if empty.
func reasoningBlock(m *sessionsv1.Message) string {
	if strings.TrimSpace(m.GetReasoning()) == "" {
		return ""
	}
	return "<think>\n" + m.GetReasoning() + "\n</think>\n"
}

// withThink prepends an empty <think> block if content does not already contain one.
func withThink(content string) string {
	if strings.Contains(content, "<think>") {
		return content
	}
	return "<think>\n</think>\n" + content
}

// callTurn formats an assistant reply with reasoning, text, and <tool_call> blocks.
func callTurn(m *sessionsv1.Message) (string, error) {
	content := reasoningBlock(m)
	if text := sentText(m); strings.TrimSpace(text) != "" {
		content += Scratchpad(text) + "\n"
	}
	for _, call := range m.GetToolCalls() {
		var arguments any = jsonx.NewObject()
		if raw := call.GetArguments(); raw != "" {
			decoded, err := jsonx.Decode([]byte(raw))
			if err != nil {
				log.Warn().Str("arguments", strs.Head(raw, 100)).Msg("Unexpected invalid JSON in trajectory conversion")
			} else {
				arguments = decoded
			}
		}
		block, err := jsonx.Encode(jsonx.NewObject("name", call.GetName(), "arguments", arguments))
		if err != nil {
			return "", err
		}
		content += "<tool_call>\n" + string(block) + "\n</tool_call>\n"
	}
	return strings.TrimRightFunc(withThink(content), unicode.IsSpace), nil
}

// toolResponses collects contiguous tool result messages starting at start into <tool_response> blocks
// and returns the index of the next non-tool message.
func toolResponses(m *sessionsv1.Message, messages []*sessionsv1.Message, start int) ([]string, int, error) {
	calls := m.GetToolCalls()
	var responses []string
	j := start
	for ; j < len(messages) && messages[j].GetRole() == sessionsv1.Role_ROLE_TOOL; j++ {
		result := messages[j]
		var content any = sentText(result)
		if text := strings.TrimSpace(sentText(result)); strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[") {
			if parsed, err := jsonx.Decode([]byte(sentText(result))); err == nil {
				content = parsed
			}
		}
		name := ""
		for _, call := range calls {
			if result.GetToolCallId() != "" && call.GetId() == result.GetToolCallId() {
				name = call.GetName()
				break
			}
		}
		if place := len(responses); name == "" && place < len(calls) {
			name = calls[place].GetName()
		}
		block, err := jsonx.Encode(jsonx.NewObject("tool_call_id", result.GetToolCallId(), "name", cmp.Or(name, result.GetToolName(), "unknown"),
			"content", content))
		if err != nil {
			return nil, 0, err
		}
		responses = append(responses, "<tool_response>\n"+string(block)+"\n</tool_response>")
	}
	return responses, j, nil
}

// Completed reports whether t ended with a non-failed, non-empty assistant text response (with no tool calls).
func Completed(t *sessionsv1.Transcript) bool {
	messages := trajectoryMessages(t)
	if len(messages) == 0 {
		return false
	}
	last := messages[len(messages)-1]
	return last.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(last.GetToolCalls()) == 0 && !last.GetFailed() &&
		strings.TrimSpace(last.GetText()) != ""
}

// Stamp formats a local timestamp for trajectory entries, omitting fractional seconds when zero.
func Stamp(at time.Time) string {
	text := at.Format("2006-01-02T15:04:05")
	if micro := at.Nanosecond() / 1000; micro != 0 {
		text += fmt.Sprintf(".%06d", micro)
	}
	return text
}

// Entry builds a top-level trajectory JSONL object.
func Entry(conversations []any, model string, completed bool, at time.Time) *jsonx.Object {
	return jsonx.NewObject("conversations", conversations, "timestamp", Stamp(at), "model", model, "completed", completed)
}

// FileMask forces file redaction on text for trajectory exports.
func FileMask(text string) string {
	return redact.File(text, true)
}

// XML tags wrapping JSON bodies in trajectory turns.
var jsonTags = []string{"tool_call", "tool_response"}

// jsonBlock records byte offsets for an XML-wrapped JSON block and its trimmed inner body.
type jsonBlock struct{ start, bodyStart, bodyEnd, end int }

// nextTag finds the earliest opening tag from jsonTags at or after from, returning -1 if none is found.
func nextTag(text string, from int) (int, string) {
	at, tag := -1, ""
	for _, name := range jsonTags {
		if i := strings.Index(text[from:], "<"+name+">"); i >= 0 && (at < 0 || from+i < at) {
			at, tag = from+i, name
		}
	}
	return at, tag
}

// jsonBlocks returns all balanced <tool_call> and <tool_response> blocks in text in order.
func jsonBlocks(text string) []jsonBlock {
	var blocks []jsonBlock
	for from := 0; from < len(text); {
		open, tag := nextTag(text, from)
		if open < 0 {
			break
		}
		bodyStart := open + len(tag) + 2
		for bodyStart < len(text) {
			r, size := utf8.DecodeRuneInString(text[bodyStart:])
			if !unicode.IsSpace(r) {
				break
			}
			bodyStart += size
		}
		closing := "</" + tag + ">"
		rel := strings.Index(text[bodyStart:], closing)
		if rel < 0 {
			from = open + 1
			continue
		}
		at := bodyStart + rel
		bodyEnd := at
		for bodyEnd > bodyStart {
			r, size := utf8.DecodeLastRuneInString(text[bodyStart:bodyEnd])
			if !unicode.IsSpace(r) {
				break
			}
			bodyEnd -= size
		}
		blocks = append(blocks, jsonBlock{start: open, bodyStart: bodyStart, bodyEnd: bodyEnd, end: at + len(closing)})
		from = at + len(closing)
	}
	return blocks
}

// Mask recursively applies mask across trajectory JSON structures, parsing <tool_call> and <tool_response>
// payloads before masking so redaction never breaks JSON syntax.
func Mask(value any, mask func(text string) string) any {
	switch v := value.(type) {
	case string:
		return maskText(v, mask)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = Mask(item, mask)
		}
		return out
	case *jsonx.Object:
		if v == nil {
			return value
		}
		out := jsonx.NewObject()
		for _, key := range v.Keys() {
			out.Set(key, Mask(v.Value(key), mask))
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = Mask(item, mask)
		}
		return out
	}
	return value
}

// maskText masks embedded JSON tool blocks structurally and surrounding prose as plain text.
func maskText(text string, mask func(text string) string) string {
	var b strings.Builder
	pos := 0
	for _, block := range jsonBlocks(text) {
		decoded, err := jsonx.Decode([]byte(text[block.bodyStart:block.bodyEnd]))
		if err != nil {
			continue
		}
		masked := maskJSON(decoded, mask)
		body, err := jsonx.Encode(masked)
		if err != nil {
			continue
		}
		// Fall back to structured leaf masking when raw text redaction still detects patterns (e.g. credential numbers).
		if redact.Text("", string(body), redact.Mode{Force: true}) != string(body) {
			if body, err = jsonx.Encode(redact.Structured("", masked)); err != nil {
				continue
			}
		}
		b.WriteString(mask(text[pos:block.start]))
		b.WriteString(text[block.start:block.bodyStart])
		b.Write(body)
		b.WriteString(text[block.bodyEnd:block.end])
		pos = block.end
	}
	b.WriteString(mask(text[pos:]))
	return b.String()
}

// maskJSON recursively masks keys and values in a decoded tool block JSON value.
func maskJSON(value any, mask func(text string) string) any {
	field := func(key string, item any) any {
		if s, ok := item.(string); ok {
			return maskField(key, s, mask)
		}
		return maskJSON(item, mask)
	}
	switch v := value.(type) {
	case *jsonx.Object:
		if v == nil {
			return value
		}
		out := jsonx.NewObject()
		for _, key := range v.Keys() {
			safe := mask(key)
			out.Set(safe, field(safe, v.Value(key)))
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			safe := mask(key)
			out[safe] = field(safe, item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = maskJSON(item, mask)
		}
		return out
	}
	return Mask(value, mask)
}

// maskField masks value as text, retrying as a single-key JSON object if unchanged so key-based
// credential rules can match; returns "***" if the masked JSON fails to parse.
func maskField(key, value string, mask func(text string) string) any {
	if cleaned := maskText(value, mask); cleaned != value {
		return cleaned
	}
	doc, err := jsonx.Encode(jsonx.NewObject(key, value))
	if err != nil {
		return "***"
	}
	decoded, err := jsonx.Decode([]byte(mask(string(doc))))
	if err != nil {
		return "***"
	}
	fields, ok := decoded.(*jsonx.Object)
	if !ok {
		return "***"
	}
	masked, ok := fields.Get(key)
	if !ok {
		return "***"
	}
	return masked
}
