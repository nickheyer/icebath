package server

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// chat implements the OpenAI Chat Completions API dialect.
type chat struct{}

type chatCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatBody struct {
	Model    string `json:"model"`
	Messages []struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCalls  []chatCall      `json:"tool_calls"`
		ToolCallID string          `json:"tool_call_id"`
		Reasoning  string          `json:"reasoning_content"`
	} `json:"messages"`
	Tools          []map[string]any `json:"tools"`
	Stream         any              `json:"stream"`
	MaxTokens      int              `json:"max_tokens"`
	MaxCompletion  int              `json:"max_completion_tokens"`
	Temperature    *float64         `json:"temperature"`
	Effort         string           `json:"reasoning_effort"`
	ResponseFormat *struct {
		Type   string `json:"type"`
		Schema *struct {
			Name   string         `json:"name"`
			Schema map[string]any `json:"schema"`
			Strict bool           `json:"strict"`
		} `json:"json_schema"`
	} `json:"response_format"`
}

// flag interprets boolean, numeric, or string stream flags.
func flag(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return config.Yes(v)
	}
	return false
}

// invalid constructs a 400 Bad Request failure.
func invalid(message string, args ...any) *failure {
	return &failure{Status: http.StatusBadRequest, Kind: "invalid_request", Message: fmt.Sprintf(message, args...)}
}

// picture decodes a base64 data URL image; remote URLs are rejected.
func picture(address string) (*sessionsv1.Media, error) {
	rest, ok := strings.CutPrefix(address, "data:")
	head, data, found := strings.Cut(rest, ",")
	if !ok || !found || !strings.HasSuffix(head, ";base64") {
		return nil, invalid("Only base64 data URLs are supported for images.")
	}
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil, invalid("Invalid base64 image data URL.")
	}
	return &sessionsv1.Media{MimeType: strings.TrimSuffix(head, ";base64"), Data: decoded}, nil
}

// content extracts text and media from a Chat Completions message content field.
func (chat) content(raw json.RawMessage) (string, []*sessionsv1.Media, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, nil, nil
	}
	var parts []struct {
		Type  string `json:"type"`
		Text  string `json:"text"`
		Image struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", nil, invalid("Message content must be a string or an array of content parts.")
	}
	var texts []string
	var media []*sessionsv1.Media
	for _, part := range parts {
		switch part.Type {
		case "text", "input_text":
			texts = append(texts, part.Text)
		case "image_url":
			shown, err := picture(part.Image.URL)
			if err != nil {
				return "", nil, err
			}
			media = append(media, shown)
		default:
			return "", nil, invalid("Unsupported content part type %q; expected text or image_url.", part.Type)
		}
	}
	return strings.Join(texts, "\n"), media, nil
}

func (c chat) read(raw []byte) (*provider.Request, string, bool, error) {
	var body chatBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, "", false, invalid("Invalid Chat Completions JSON request body.")
	}
	if len(body.Messages) == 0 {
		return nil, "", false, invalid("Request requires a non-empty messages array.")
	}
	request := &provider.Request{MaxTokens: cmp.Or(body.MaxCompletion, body.MaxTokens), Temperature: body.Temperature,
		Reasoning: provider.ReasoningRequest{Effort: strings.ToLower(strings.TrimSpace(body.Effort))}}
	for _, tool := range body.Tools {
		if kind, _ := tool["type"].(string); kind == "function" {
			request.Tools = append(request.Tools, tool)
		}
	}
	if format := body.ResponseFormat; format != nil && format.Type == "json_schema" && format.Schema != nil {
		request.Format = &provider.Format{Name: format.Schema.Name, Schema: format.Schema.Schema, Strict: format.Schema.Strict}
	}
	names := map[string]string{}
	for _, m := range body.Messages {
		text, media, err := c.content(m.Content)
		if err != nil {
			return nil, "", false, err
		}
		message := &sessionsv1.Message{Text: text, Media: media}
		switch m.Role {
		case "system", "developer":
			message.Role = sessionsv1.Role_ROLE_SYSTEM
		case "user":
			message.Role = sessionsv1.Role_ROLE_USER
		case "assistant":
			message.Role, message.Reasoning = sessionsv1.Role_ROLE_ASSISTANT, m.Reasoning
			for _, call := range m.ToolCalls {
				names[call.ID] = call.Function.Name
				message.ToolCalls = append(message.ToolCalls, &sessionsv1.ToolCall{Id: call.ID, Name: call.Function.Name,
					Arguments: cmp.Or(call.Function.Arguments, "{}")})
			}
		case "tool":
			message.Role, message.ToolCallId, message.ToolName = sessionsv1.Role_ROLE_TOOL, m.ToolCallID, names[m.ToolCallID]
		default:
			return nil, "", false, invalid("Unsupported message role %q; expected system, developer, user, assistant, or tool.", m.Role)
		}
		request.Messages = append(request.Messages, message)
	}
	return request, body.Model, flag(body.Stream), nil
}

// chatFinish maps response.FinishReason to a Chat Completions finish_reason.
func chatFinish(response *provider.Response) string {
	switch {
	case len(response.Message.GetToolCalls()) > 0:
		return "tool_calls"
	case response.FinishReason == "length" || response.FinishReason == "max_tokens":
		return "length"
	case response.FinishReason == "content_filter":
		return "content_filter"
	}
	return "stop"
}

// chatUsage formats provider.Usage as an OpenAI usage object.
func chatUsage(used *provider.Usage) map[string]any {
	if used == nil {
		return nil
	}
	prompt := used.Input + used.CacheRead + used.CacheWrite
	return map[string]any{"prompt_tokens": prompt, "completion_tokens": used.Output, "total_tokens": prompt + used.Output,
		"prompt_tokens_details": map[string]any{"cached_tokens": used.CacheRead}, "completion_tokens_details": map[string]any{"reasoning_tokens": used.Reasoning}}
}

// chatCalls formats tool calls for Chat Completions responses or stream deltas.
func chatCalls(calls []*sessionsv1.ToolCall, indexed bool) []any {
	out := make([]any, len(calls))
	for i, call := range calls {
		written := map[string]any{"id": call.GetId(), "type": "function",
			"function": map[string]any{"name": call.GetName(), "arguments": cmp.Or(call.GetArguments(), "{}")}}
		if indexed {
			written["index"] = i
		}
		out[i] = written
	}
	return out
}

func (chat) answer(w http.ResponseWriter, model string, response *provider.Response) {
	message := map[string]any{"role": "assistant", "content": nil}
	if text := response.Message.GetText(); text != "" {
		message["content"] = text
	}
	if reasoning := response.Message.GetReasoning(); reasoning != "" {
		message["reasoning_content"] = reasoning
	}
	if calls := response.Message.GetToolCalls(); len(calls) > 0 {
		message["tool_calls"] = chatCalls(calls, false)
	}
	body := map[string]any{"id": "chatcmpl-" + strs.Random(24), "object": "chat.completion", "created": time.Now().Unix(), "model": model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": chatFinish(response)}}}
	if used := chatUsage(response.Usage); used != nil {
		body["usage"] = used
	}
	write(w, http.StatusOK, body)
}

// openAIError formats a failure as an OpenAI error payload.
func openAIError(f *failure) map[string]any {
	kinds := map[string]string{"invalid_request": "invalid_request_error", "authentication": "authentication_error",
		"permission": "permission_error", "not_found": "not_found_error", "rate_limit": "rate_limit_error", "overloaded": "server_error"}
	return map[string]any{"error": map[string]any{"message": f.Message, "type": cmp.Or(kinds[f.Kind], "api_error"), "param": nil, "code": f.Kind}}
}

func (chat) fail(w http.ResponseWriter, f *failure) {
	headed(w, f)
	write(w, f.Status, openAIError(f))
}

type chatStream struct {
	w         http.ResponseWriter
	out       *httpx.Events
	id, model string
	created   int64
	wrote     bool
}

func (chat) stream(w http.ResponseWriter, model string) streaming {
	return &chatStream{w: w, id: "chatcmpl-" + strs.Random(24), model: model, created: time.Now().Unix()}
}

func (s *chatStream) started() bool {
	return s.out != nil
}

func (s *chatStream) start() {
	if s.out != nil {
		return
	}
	s.out = httpx.NewEvents(s.w)
	s.chunk(map[string]any{"role": "assistant", "content": ""}, nil)
}

func (s *chatStream) chunk(delta map[string]any, finish any) map[string]any {
	s.start()
	chunk := map[string]any{"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": s.model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	s.out.Send("", chunk)
	return chunk
}

func (s *chatStream) event(event provider.StreamEvent) error {
	switch event.Kind {
	case provider.EventTextDelta:
		if event.Text == "" {
			return nil
		}
		s.wrote = true
		s.chunk(map[string]any{"content": event.Text}, nil)
	case provider.EventReasoningDelta:
		if event.Text == "" {
			return nil
		}
		s.chunk(map[string]any{"reasoning_content": event.Text}, nil)
	}
	return nil
}

func (s *chatStream) end(response *provider.Response) {
	s.start()
	if text := response.Message.GetText(); !s.wrote && text != "" {
		s.chunk(map[string]any{"content": text}, nil)
	}
	if calls := response.Message.GetToolCalls(); len(calls) > 0 {
		s.chunk(map[string]any{"tool_calls": chatCalls(calls, true)}, nil)
	}
	last := map[string]any{"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": s.model,
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": chatFinish(response)}}}
	if used := chatUsage(response.Usage); used != nil {
		last["usage"] = used
	}
	s.out.Send("", last)
	s.out.Send("", "[DONE]")
}

func (s *chatStream) fail(f *failure) {
	s.start()
	s.out.Send("", openAIError(f))
	s.out.Send("", "[DONE]")
}
