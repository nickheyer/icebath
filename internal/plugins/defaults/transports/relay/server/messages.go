package server

import (
	"cmp"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// messages implements the Anthropic Messages API dialect.
type messages struct{}

// block represents a content block in an Anthropic Messages payload.
type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Source    *struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	} `json:"source"`
}

// blocks decodes a message content field as a string or block array.
func blocks(raw json.RawMessage) ([]block, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return []block{{Type: "text", Text: text}}, nil
	}
	var list []block
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, invalid("Message content must be a string or an array of content blocks.")
	}
	return list, nil
}

// shown extracts text and media from Anthropic content blocks.
func (messages) shown(list []block) (string, []*sessionsv1.Media, error) {
	var texts []string
	var media []*sessionsv1.Media
	for _, b := range list {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "image":
			if b.Source == nil || b.Source.Type != "base64" {
				return "", nil, invalid("Only base64 image sources are supported.")
			}
			shown, err := picture("data:" + b.Source.MediaType + ";base64," + b.Source.Data)
			if err != nil {
				return "", nil, err
			}
			media = append(media, shown)
		}
	}
	return strings.Join(texts, "\n"), media, nil
}

func (m messages) read(raw []byte) (*provider.Request, string, bool, error) {
	var body struct {
		Model     string          `json:"model"`
		MaxTokens int             `json:"max_tokens"`
		System    json.RawMessage `json:"system"`
		Messages  []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			Schema      map[string]any `json:"input_schema"`
		} `json:"tools"`
		Stream      any      `json:"stream"`
		Temperature *float64 `json:"temperature"`
		Thinking    *struct {
			Type   string `json:"type"`
			Budget int    `json:"budget_tokens"`
		} `json:"thinking"`
		OutputConfig *struct {
			Effort string `json:"effort"`
		} `json:"output_config"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, "", false, invalid("Invalid Anthropic Messages JSON request body.")
	}
	if len(body.Messages) == 0 {
		return nil, "", false, invalid("Request requires a non-empty messages array.")
	}
	request := &provider.Request{MaxTokens: body.MaxTokens, Temperature: body.Temperature}
	outputEffort := ""
	if body.OutputConfig != nil {
		outputEffort = strings.ToLower(strings.TrimSpace(body.OutputConfig.Effort))
		if outputEffort != "" && provider.Rung(outputEffort) < 0 {
			return nil, "", false, invalid("Unsupported effort %q; expected one of %s.", outputEffort, strings.Join(provider.Ladder, ", "))
		}
	}
	if thinking := body.Thinking; thinking != nil {
		switch {
		case thinking.Type == "disabled":
			request.Reasoning.Effort = "none"
		case thinking.Type == "adaptive":
			request.Reasoning.Effort = cmp.Or(outputEffort, "high")
		case thinking.Budget >= 16_000:
			request.Reasoning.Effort = "high"
		case thinking.Budget >= 4_000:
			request.Reasoning.Effort = "medium"
		case thinking.Type == "enabled":
			request.Reasoning.Effort = "low"
		}
	} else if outputEffort != "" {
		request.Reasoning.Effort = outputEffort
	}
	for _, tool := range body.Tools {
		schema := tool.Schema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		request.Tools = append(request.Tools, map[string]any{"type": "function",
			"function": map[string]any{"name": tool.Name, "description": tool.Description, "parameters": schema}})
	}
	system, err := blocks(body.System)
	if err != nil {
		return nil, "", false, err
	}
	if text, _, _ := m.shown(system); text != "" {
		request.Messages = append(request.Messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: text})
	}
	names := map[string]string{}
	for _, said := range body.Messages {
		list, err := blocks(said.Content)
		if err != nil {
			return nil, "", false, err
		}
		switch said.Role {
		case "assistant":
			message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT}
			var texts, thoughts []string
			for _, b := range list {
				switch b.Type {
				case "text":
					texts = append(texts, b.Text)
				case "thinking":
					thoughts = append(thoughts, b.Thinking)
				case "tool_use":
					names[b.ID] = b.Name
					rawInput := strings.TrimSpace(string(b.Input))
					if rawInput == "" || rawInput == "null" {
						rawInput = "{}"
					}
					message.ToolCalls = append(message.ToolCalls, &sessionsv1.ToolCall{Id: b.ID, Name: b.Name,
						Arguments: rawInput})
				}
			}
			message.Text, message.Reasoning = strings.Join(texts, "\n"), strings.Join(thoughts, "\n")
			request.Messages = append(request.Messages, message)
		case "user":
			var rest []block
			for _, b := range list {
				if b.Type != "tool_result" {
					rest = append(rest, b)
					continue
				}
				inner, err := blocks(b.Content)
				if err != nil {
					return nil, "", false, err
				}
				text, media, err := m.shown(inner)
				if err != nil {
					return nil, "", false, err
				}
				request.Messages = append(request.Messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: b.ToolUseID,
					ToolName: names[b.ToolUseID], Text: text, Media: media, Failed: b.IsError})
			}
			if len(rest) > 0 {
				text, media, err := m.shown(rest)
				if err != nil {
					return nil, "", false, err
				}
				request.Messages = append(request.Messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text, Media: media})
			}
		default:
			return nil, "", false, invalid("Unsupported message role %q; expected user or assistant.", said.Role)
		}
	}
	return request, body.Model, flag(body.Stream), nil
}

// stopReason maps response.FinishReason to an Anthropic stop_reason.
func stopReason(response *provider.Response) string {
	switch {
	case len(response.Message.GetToolCalls()) > 0:
		return "tool_use"
	case response.FinishReason == "length" || response.FinishReason == "max_tokens":
		return "max_tokens"
	}
	return "end_turn"
}

// anthropicUsage formats provider.Usage as an Anthropic usage object.
func anthropicUsage(used *provider.Usage) map[string]any {
	if used == nil {
		return map[string]any{"input_tokens": 0, "output_tokens": 0}
	}
	return map[string]any{"input_tokens": used.Input, "output_tokens": used.Output, "cache_read_input_tokens": used.CacheRead,
		"cache_creation_input_tokens": used.CacheWrite}
}

// input decodes JSON tool call arguments as a non-nil object for Anthropic tool_use blocks.
func input(arguments string) map[string]any {
	var value map[string]any
	if json.Unmarshal([]byte(cmp.Or(strings.TrimSpace(arguments), "{}")), &value) != nil || value == nil {
		return map[string]any{}
	}
	return value
}

func (messages) answer(w http.ResponseWriter, model string, response *provider.Response) {
	content := []any{}
	if reasoning := response.Message.GetReasoning(); reasoning != "" {
		content = append(content, map[string]any{"type": "thinking", "thinking": reasoning, "signature": ""})
	}
	if text := response.Message.GetText(); text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	for _, call := range response.Message.GetToolCalls() {
		content = append(content, map[string]any{"type": "tool_use", "id": call.GetId(), "name": call.GetName(), "input": input(call.GetArguments())})
	}
	write(w, http.StatusOK, map[string]any{"id": "msg_" + strs.Random(12), "type": "message", "role": "assistant", "model": model,
		"content": content, "stop_reason": stopReason(response), "stop_sequence": nil, "usage": anthropicUsage(response.Usage)})
}

// anthropicError formats a failure as an Anthropic error payload.
func anthropicError(f *failure) map[string]any {
	kinds := map[string]string{"invalid_request": "invalid_request_error", "authentication": "authentication_error",
		"permission": "permission_error", "not_found": "not_found_error", "rate_limit": "rate_limit_error", "overloaded": "overloaded_error"}
	return map[string]any{"type": "error", "error": map[string]any{"type": cmp.Or(kinds[f.Kind], "api_error"), "message": f.Message}}
}

func (messages) fail(w http.ResponseWriter, f *failure) {
	headed(w, f)
	write(w, f.Status, anthropicError(f))
}

type messagesStream struct {
	w     http.ResponseWriter
	model string
	out   *httpx.Events
	// Next block index and currently open block type.
	index int
	open  string
	wrote bool
	// Ends the keepalive comments of the stream, nil until it started
	quiet func()
}

func (messages) stream(w http.ResponseWriter, model string) streaming {
	return &messagesStream{w: w, model: model}
}

func (s *messagesStream) started() bool {
	return s.out != nil
}

func (s *messagesStream) start() {
	if s.out != nil {
		return
	}
	s.out = httpx.NewEvents(s.w)
	s.quiet = s.out.Keepalive(httpx.BeatEvery)
	s.out.Send("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_" + strs.Random(12), "type": "message",
		"role": "assistant", "model": s.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": anthropicUsage(nil)}})
}

func (s *messagesStream) stop() {
	if s.quiet != nil {
		s.quiet()
	}
}

// begin starts a new content block of kind, closing any open block of a different kind.
func (s *messagesStream) begin(kind string, start map[string]any) {
	s.start()
	if s.open == kind {
		return
	}
	s.close()
	s.open = kind
	s.out.Send("content_block_start", map[string]any{"type": "content_block_start", "index": s.index, "content_block": start})
}

func (s *messagesStream) close() {
	if s.open == "" {
		return
	}
	s.out.Send("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.index})
	s.open = ""
	s.index++
}

func (s *messagesStream) delta(delta map[string]any) {
	s.start()
	s.out.Send("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.index, "delta": delta})
}

func (s *messagesStream) event(event provider.StreamEvent) error {
	switch event.Kind {
	case provider.EventOpened:
		if !s.started() {
			copyLimitHeaders(s.w.Header(), event.Header)
		}
	case provider.EventTextDelta:
		if event.Text == "" {
			return nil
		}
		s.wrote = true
		s.begin("text", map[string]any{"type": "text", "text": ""})
		s.delta(map[string]any{"type": "text_delta", "text": event.Text})
	case provider.EventReasoningDelta:
		if event.Text == "" {
			return nil
		}
		s.begin("thinking", map[string]any{"type": "thinking", "thinking": ""})
		s.delta(map[string]any{"type": "thinking_delta", "thinking": event.Text})
	}
	return nil
}

func (s *messagesStream) end(response *provider.Response) {
	s.start()
	if text := response.Message.GetText(); !s.wrote && text != "" {
		s.begin("text", map[string]any{"type": "text", "text": ""})
		s.delta(map[string]any{"type": "text_delta", "text": text})
	}
	for _, call := range response.Message.GetToolCalls() {
		s.close()
		s.begin("tool_use", map[string]any{"type": "tool_use", "id": call.GetId(), "name": call.GetName(), "input": map[string]any{}})
		args := strings.TrimSpace(call.GetArguments())
		if args == "" || args == "null" {
			args = "{}"
		}
		s.delta(map[string]any{"type": "input_json_delta", "partial_json": args})
		s.close()
	}
	s.close()
	s.out.Send("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stopReason(response),
		"stop_sequence": nil}, "usage": anthropicUsage(response.Usage)})
	s.out.Send("message_stop", map[string]any{"type": "message_stop"})
}

func (s *messagesStream) fail(f *failure) {
	s.start()
	s.out.Send("error", anthropicError(f))
}
