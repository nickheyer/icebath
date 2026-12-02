package server

import (
	"cmp"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// OpenAI's responses, which Codex and newer programs speak; the relay keeps no answer, so every request tells the whole conversation
type responses struct{}

// One item of the input of a request
type item struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	CallID  string          `json:"call_id"`
	Name    string          `json:"name"`
	Args    string          `json:"arguments"`
	Output  json.RawMessage `json:"output"`
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
}

// The text and pictures of the content of a message item, as text or as parts
func (responses) content(raw json.RawMessage) (string, []*sessionsv1.Media, error) {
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
		Image string `json:"image_url"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", nil, invalid("The content of an item is neither text nor a list of parts.")
	}
	var texts []string
	var media []*sessionsv1.Media
	for _, part := range parts {
		switch part.Type {
		case "input_text", "output_text", "text":
			texts = append(texts, part.Text)
		case "input_image":
			shown, err := picture(part.Image)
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

func (rs responses) read(raw []byte) (*provider.Request, string, bool, error) {
	var body struct {
		Model        string          `json:"model"`
		Instructions string          `json:"instructions"`
		Input        json.RawMessage `json:"input"`
		Tools        []struct {
			Type        string         `json:"type"`
			Name        string         `json:"name"`
			Description string         `json:"description"`
			Parameters  map[string]any `json:"parameters"`
			Strict      *bool          `json:"strict"`
		} `json:"tools"`
		Stream      any      `json:"stream"`
		MaxOutput   int      `json:"max_output_tokens"`
		Temperature *float64 `json:"temperature"`
		Reasoning   *struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
		Text *struct {
			Format *struct {
				Type   string         `json:"type"`
				Name   string         `json:"name"`
				Schema map[string]any `json:"schema"`
				Strict bool           `json:"strict"`
			} `json:"format"`
		} `json:"text"`
		Previous string `json:"previous_response_id"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, "", false, invalid("The body of the request is no JSON of responses.")
	}
	if body.Previous != "" {
		return nil, "", false, invalid("The relay keeps no answers, so it can't go on from previous_response_id. Send the whole input, as " +
			"with store set to false.")
	}
	request := &provider.Request{MaxTokens: body.MaxOutput, Temperature: body.Temperature}
	if body.Reasoning != nil {
		request.Reasoning.Effort = strings.ToLower(strings.TrimSpace(body.Reasoning.Effort))
	}
	if body.Text != nil && body.Text.Format != nil && body.Text.Format.Type == "json_schema" {
		format := body.Text.Format
		request.Format = &provider.Format{Name: format.Name, Schema: format.Schema, Strict: format.Strict}
	}
	for _, tool := range body.Tools {
		if tool.Type != "function" {
			continue
		}
		parameters := tool.Parameters
		if parameters == nil {
			parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		function := map[string]any{"name": tool.Name, "description": tool.Description, "parameters": parameters}
		if tool.Strict != nil {
			function["strict"] = *tool.Strict
		}
		request.Tools = append(request.Tools, map[string]any{"type": "function", "function": function})
	}
	if instructions := strings.TrimSpace(body.Instructions); instructions != "" {
		request.Messages = append(request.Messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: instructions})
	}
	var text string
	if json.Unmarshal(body.Input, &text) == nil {
		request.Messages = append(request.Messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text})
		return request, body.Model, flag(body.Stream), nil
	}
	var items []item
	if err := json.Unmarshal(body.Input, &items); err != nil || len(items) == 0 {
		return nil, "", false, invalid("The request has no input. Send it as text, or as a list of items under input.")
	}
	names := map[string]string{}
	var thought string
	// The assistant message calls of tools join, as the items of one answer come one after another
	last := func() *sessionsv1.Message {
		if n := len(request.Messages); n > 0 && request.Messages[n-1].GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			return request.Messages[n-1]
		}
		message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT}
		request.Messages = append(request.Messages, message)
		return message
	}
	for _, it := range items {
		switch cmp.Or(it.Type, "message") {
		case "message":
			said, media, err := rs.content(it.Content)
			if err != nil {
				return nil, "", false, err
			}
			switch it.Role {
			case "system", "developer":
				request.Messages = append(request.Messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: said})
			case "user":
				request.Messages = append(request.Messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: said, Media: media})
			case "assistant":
				message := last()
				message.Text = strings.TrimSpace(message.GetText() + "\n" + said)
				message.Reasoning, thought = thought, ""
			default:
				return nil, "", false, invalid("A message's role is system, developer, user or assistant, not %s.", it.Role)
			}
		case "reasoning":
			for _, part := range it.Summary {
				thought = strings.TrimSpace(thought + "\n" + part.Text)
			}
		case "function_call":
			names[it.CallID] = it.Name
			message := last()
			if thought != "" {
				message.Reasoning, thought = thought, ""
			}
			message.ToolCalls = append(message.ToolCalls, &sessionsv1.ToolCall{Id: it.CallID, Name: it.Name, Arguments: cmp.Or(it.Args, "{}")})
		case "function_call_output":
			output, media, err := rs.content(it.Output)
			if err != nil {
				return nil, "", false, err
			}
			request.Messages = append(request.Messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: it.CallID,
				ToolName: names[it.CallID], Text: output, Media: media})
		default:
			return nil, "", false, invalid("The relay takes input items of messages, reasoning, function calls and their outputs, not %s.", it.Type)
		}
	}
	return request, body.Model, flag(body.Stream), nil
}

// What a response used, as the responses API writes it
func responsesUsage(used *provider.Usage) map[string]any {
	if used == nil {
		return nil
	}
	in := used.Input + used.CacheRead + used.CacheWrite
	return map[string]any{"input_tokens": in, "input_tokens_details": map[string]any{"cached_tokens": used.CacheRead},
		"output_tokens": used.Output, "output_tokens_details": map[string]any{"reasoning_tokens": used.Reasoning}, "total_tokens": in + used.Output}
}

// The items an answer holds: its reasoning, its message and its calls of tools
func outputs(response *provider.Response) []any {
	var out []any
	if reasoning := response.Message.GetReasoning(); reasoning != "" {
		out = append(out, map[string]any{"type": "reasoning", "id": "rs_" + strs.Random(12),
			"summary": []any{map[string]any{"type": "summary_text", "text": reasoning}}})
	}
	if text := response.Message.GetText(); text != "" {
		out = append(out, map[string]any{"type": "message", "id": "msg_" + strs.Random(12), "status": "completed", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}})
	}
	for _, call := range response.Message.GetToolCalls() {
		out = append(out, map[string]any{"type": "function_call", "id": "fc_" + strs.Random(12), "call_id": call.GetId(), "name": call.GetName(),
			"arguments": cmp.Or(call.GetArguments(), "{}"), "status": "completed"})
	}
	return out
}

// The envelope of a response in the state given
func envelope(id, model string, created int64, status string) map[string]any {
	return map[string]any{"id": id, "object": "response", "created_at": created, "status": status, "model": model, "output": []any{}}
}

// The status of an answer, and why it is not whole when it is not
func finished(response *provider.Response, body map[string]any) {
	body["status"] = "completed"
	if response.FinishReason == "length" || response.FinishReason == "max_tokens" {
		body["status"], body["incomplete_details"] = "incomplete", map[string]any{"reason": "max_output_tokens"}
	}
}

func (responses) answer(w http.ResponseWriter, model string, response *provider.Response) {
	body := envelope("resp_"+strs.Random(12), model, time.Now().Unix(), "completed")
	body["output"] = outputs(response)
	finished(response, body)
	if used := responsesUsage(response.Usage); used != nil {
		body["usage"] = used
	}
	write(w, http.StatusOK, body)
}

func (responses) fail(w http.ResponseWriter, f *failure) {
	headed(w, f)
	write(w, f.Status, openAIError(f))
}

type responsesStream struct {
	out     *httpx.Events
	id      string
	model   string
	created int64
	seq     int
	// The message being written and the reasoning being written, each with its place among the items, -1 for none
	text, reasoning         string
	textAt, reasoningAt, at int
	textID, reasoningID     string
}

func (responses) stream(w http.ResponseWriter, model string) streaming {
	s := &responsesStream{out: httpx.NewEvents(w), id: "resp_" + strs.Random(12), model: model, created: time.Now().Unix(), textAt: -1,
		reasoningAt: -1}
	s.send("response.created", map[string]any{"response": envelope(s.id, model, s.created, "in_progress")})
	s.send("response.in_progress", map[string]any{"response": envelope(s.id, model, s.created, "in_progress")})
	return s
}

func (s *responsesStream) send(kind string, data map[string]any) {
	data["type"], data["sequence_number"] = kind, s.seq
	s.seq++
	s.out.Send(kind, data)
}

func (s *responsesStream) event(event provider.StreamEvent) error {
	switch event.Kind {
	case provider.EventReasoningDelta:
		if s.reasoningAt < 0 {
			s.reasoningAt, s.reasoningID = s.at, "rs_"+strs.Random(12)
			s.at++
			s.send("response.output_item.added", map[string]any{"output_index": s.reasoningAt,
				"item": map[string]any{"type": "reasoning", "id": s.reasoningID, "summary": []any{}}})
		}
		s.reasoning += event.Text
		s.send("response.reasoning_summary_text.delta", map[string]any{"item_id": s.reasoningID, "output_index": s.reasoningAt,
			"summary_index": 0, "delta": event.Text})
	case provider.EventTextDelta:
		if s.textAt < 0 {
			s.textAt, s.textID = s.at, "msg_"+strs.Random(12)
			s.at++
			s.send("response.output_item.added", map[string]any{"output_index": s.textAt,
				"item": map[string]any{"type": "message", "id": s.textID, "status": "in_progress", "role": "assistant", "content": []any{}}})
			s.send("response.content_part.added", map[string]any{"item_id": s.textID, "output_index": s.textAt, "content_index": 0,
				"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
		}
		s.text += event.Text
		s.send("response.output_text.delta", map[string]any{"item_id": s.textID, "output_index": s.textAt, "content_index": 0,
			"delta": event.Text})
	}
	return nil
}

func (s *responsesStream) end(response *provider.Response) {
	var output []any
	if s.reasoningAt >= 0 {
		done := map[string]any{"type": "reasoning", "id": s.reasoningID, "summary": []any{map[string]any{"type": "summary_text", "text": s.reasoning}}}
		s.send("response.reasoning_summary_text.done", map[string]any{"item_id": s.reasoningID, "output_index": s.reasoningAt,
			"summary_index": 0, "text": s.reasoning})
		s.send("response.output_item.done", map[string]any{"output_index": s.reasoningAt, "item": done})
		output = append(output, done)
	}
	text := s.text
	if s.textAt < 0 && response.Message.GetText() != "" {
		s.event(provider.StreamEvent{Kind: provider.EventTextDelta, Text: response.Message.GetText()})
		text = s.text
	}
	if s.textAt >= 0 {
		part := map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
		done := map[string]any{"type": "message", "id": s.textID, "status": "completed", "role": "assistant", "content": []any{part}}
		s.send("response.output_text.done", map[string]any{"item_id": s.textID, "output_index": s.textAt, "content_index": 0, "text": text})
		s.send("response.content_part.done", map[string]any{"item_id": s.textID, "output_index": s.textAt, "content_index": 0, "part": part})
		s.send("response.output_item.done", map[string]any{"output_index": s.textAt, "item": done})
		output = append(output, done)
	}
	for _, call := range response.Message.GetToolCalls() {
		at, id, arguments := s.at, "fc_"+strs.Random(12), cmp.Or(call.GetArguments(), "{}")
		s.at++
		started := map[string]any{"type": "function_call", "id": id, "call_id": call.GetId(), "name": call.GetName(), "arguments": "",
			"status": "in_progress"}
		s.send("response.output_item.added", map[string]any{"output_index": at, "item": started})
		s.send("response.function_call_arguments.delta", map[string]any{"item_id": id, "output_index": at, "delta": arguments})
		s.send("response.function_call_arguments.done", map[string]any{"item_id": id, "output_index": at, "arguments": arguments})
		done := map[string]any{"type": "function_call", "id": id, "call_id": call.GetId(), "name": call.GetName(), "arguments": arguments,
			"status": "completed"}
		s.send("response.output_item.done", map[string]any{"output_index": at, "item": done})
		output = append(output, done)
	}
	body := envelope(s.id, s.model, s.created, "completed")
	if output != nil {
		body["output"] = output
	}
	finished(response, body)
	if used := responsesUsage(response.Usage); used != nil {
		body["usage"] = used
	}
	kind := "response.completed"
	if body["status"] == "incomplete" {
		kind = "response.incomplete"
	}
	s.send(kind, map[string]any{"response": body})
}

func (s *responsesStream) fail(f *failure) {
	body := envelope(s.id, s.model, s.created, "failed")
	body["error"] = map[string]any{"code": f.Kind, "message": f.Message}
	s.send("response.failed", map[string]any{"response": body})
}
