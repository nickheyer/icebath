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

// OpenAI's chat completions, which most programs speak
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

// Whether a flag of a request is set, as clients send it: true, a number or a word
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

// An invalid request, as the client is told
func invalid(message string, args ...any) *failure {
	return &failure{Status: http.StatusBadRequest, Kind: "invalid_request", Message: fmt.Sprintf(message, args...)}
}

// The picture a data URL holds. An address of the web is refused, as the relay reaches nothing but the providers
func picture(address string) (*sessionsv1.Media, error) {
	rest, ok := strings.CutPrefix(address, "data:")
	head, data, found := strings.Cut(rest, ",")
	if !ok || !found || !strings.HasSuffix(head, ";base64") {
		return nil, invalid("The relay takes pictures as data URLs of base64 alone, as it reaches nothing but the providers.")
	}
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil, invalid("A picture's data URL holds no base64 that reads.")
	}
	return &sessionsv1.Media{MimeType: strings.TrimSuffix(head, ";base64"), Data: decoded}, nil
}

// The text and pictures of the content of a message, as text or as parts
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
		return "", nil, invalid("The content of a message is neither text nor a list of parts.")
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
			return "", nil, invalid("The relay takes parts of text and pictures, not %s.", part.Type)
		}
	}
	return strings.Join(texts, "\n"), media, nil
}

func (c chat) read(raw []byte) (*provider.Request, string, bool, error) {
	var body chatBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, "", false, invalid("The body of the request is no JSON of chat completions.")
	}
	if len(body.Messages) == 0 {
		return nil, "", false, invalid("The request has no messages. Send them as a list under messages.")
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
			return nil, "", false, invalid("A message's role is system, developer, user, assistant or tool, not %s.", m.Role)
		}
		request.Messages = append(request.Messages, message)
	}
	return request, body.Model, flag(body.Stream), nil
}

// How a chat completion ended, as clients read it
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

// What a chat completion says of the tokens it used, nil when the provider told none
func chatUsage(used *provider.Usage) map[string]any {
	if used == nil {
		return nil
	}
	prompt := used.Input + used.CacheRead + used.CacheWrite
	return map[string]any{"prompt_tokens": prompt, "completion_tokens": used.Output, "total_tokens": prompt + used.Output,
		"prompt_tokens_details": map[string]any{"cached_tokens": used.CacheRead}, "completion_tokens_details": map[string]any{"reasoning_tokens": used.Reasoning}}
}

// The tool calls of an answer, as chat completions write them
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

// What the error of an answer says, in OpenAI's shape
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
	out       *httpx.Events
	id, model string
	created   int64
	wrote     bool
}

func (chat) stream(w http.ResponseWriter, model string) streaming {
	s := &chatStream{out: httpx.NewEvents(w), id: "chatcmpl-" + strs.Random(24), model: model, created: time.Now().Unix()}
	s.chunk(map[string]any{"role": "assistant", "content": ""}, nil)
	return s
}

func (s *chatStream) chunk(delta map[string]any, finish any) map[string]any {
	chunk := map[string]any{"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": s.model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	s.out.Send("", chunk)
	return chunk
}

func (s *chatStream) event(event provider.StreamEvent) error {
	switch event.Kind {
	case provider.EventTextDelta:
		s.wrote = true
		s.chunk(map[string]any{"content": event.Text}, nil)
	case provider.EventReasoningDelta:
		s.chunk(map[string]any{"reasoning_content": event.Text}, nil)
	}
	return nil
}

func (s *chatStream) end(response *provider.Response) {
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
	s.out.Send("", openAIError(f))
}
