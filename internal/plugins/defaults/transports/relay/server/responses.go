package server

import (
	"cmp"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// responses implements the stateless OpenAI Responses API dialect. A value serves one request: read records the custom tools the request
// declares, and the reply returns calls to them as custom_tool_call items.
type responses struct {
	// Names of the tools the request declares with type custom
	custom map[string]bool
}

// item represents an input item in a Responses API request.
type item struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	CallID  string          `json:"call_id"`
	Name    string          `json:"name"`
	Args    string          `json:"arguments"`
	Input   json.RawMessage `json:"input"`
	Output  json.RawMessage `json:"output"`
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
}

// customFormat is the input format of a custom tool: plain text, or a grammar in Lark or regex syntax given flat or under grammar.
type customFormat struct {
	Type       string `json:"type"`
	Syntax     string `json:"syntax"`
	Definition string `json:"definition"`
	Grammar    *struct {
		Syntax     string `json:"syntax"`
		Definition string `json:"definition"`
	} `json:"grammar"`
}

// customParam names the one parameter of the function standing in for a custom tool upstream, which carries the freeform input.
const customParam = "input"

// declare records a tool name a request declares, refusing a nameless tool and a name declared twice, since calls are told apart by name.
func declare(declared map[string]bool, name string) error {
	if strings.TrimSpace(name) == "" {
		return invalid("Every function and custom tool needs a name.")
	}
	if declared[name] {
		return invalid("Tool %q is declared more than once. Give each tool its own name.", name)
	}
	declared[name] = true
	return nil
}

// customFunction returns the function standing in for a custom tool: one required string parameter holding the freeform input, with a regex
// grammar as its pattern or a Lark grammar in its description.
func customFunction(name, description string, format *customFormat) (map[string]any, error) {
	input := map[string]any{"type": "string"}
	if format != nil {
		syntax, definition := format.Syntax, format.Definition
		if format.Grammar != nil {
			syntax, definition = cmp.Or(syntax, format.Grammar.Syntax), cmp.Or(definition, format.Grammar.Definition)
		}
		switch format.Type {
		case "", "text":
		case "grammar":
			if strings.TrimSpace(definition) == "" {
				return nil, invalid("Custom tool %q has a grammar format without a definition.", name)
			}
			switch strings.ToLower(strings.TrimSpace(syntax)) {
			case "regex":
				input["pattern"] = definition
			case "lark":
				input["description"] = "Text that matches this Lark grammar:\n" + definition
			default:
				return nil, invalid("Custom tool %q uses grammar syntax %q. Use lark or regex.", name, syntax)
			}
		default:
			return nil, invalid("Custom tool %q uses format %q. Use text or grammar.", name, format.Type)
		}
	}
	parameters := map[string]any{"type": "object", "properties": map[string]any{customParam: input}, "required": []string{customParam},
		"additionalProperties": false}
	return map[string]any{"name": name, "description": description, "parameters": parameters}, nil
}

// wrapped returns the arguments of the function standing in for a custom tool, holding input under customParam without HTML escaping.
func wrapped(input string) string {
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.Encode(map[string]string{customParam: input})
	return strings.TrimSuffix(out.String(), "\n")
}

// customInput recovers the freeform input of a custom tool call from the arguments of the function standing in for it: the input string
// (or the only member, when the model named it otherwise), the JSON text of a non-string input, nothing for empty arguments, and the
// arguments themselves when they are not a JSON object or hold several members without an input.
func customInput(arguments string) string {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return ""
	}
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(trimmed), &object) != nil {
		return arguments
	}
	raw, ok := object[customParam]
	if !ok && len(object) == 1 {
		for _, only := range object {
			raw, ok = only, true
		}
	}
	switch {
	case !ok && len(object) == 0:
		return ""
	case !ok:
		return arguments
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	if string(raw) == "null" {
		return ""
	}
	return string(raw)
}

// content extracts text and media from a Responses item content field.
func (*responses) content(raw json.RawMessage) (string, []*sessionsv1.Media, error) {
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
		return "", nil, invalid("Item content must be a string or an array of content parts.")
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
			return "", nil, invalid("Unsupported content part type %q; expected text or image.", part.Type)
		}
	}
	return strings.Join(texts, "\n"), media, nil
}

func (rs *responses) read(raw []byte) (*provider.Request, string, bool, error) {
	rs.custom = map[string]bool{}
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
			Format      *customFormat  `json:"format"`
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
		return nil, "", false, invalid("Invalid Responses API JSON request body.")
	}
	if body.Previous != "" {
		return nil, "", false, invalid("Relay is stateless and does not support previous_response_id. Send the full input with store=false.")
	}
	request := &provider.Request{MaxTokens: body.MaxOutput, Temperature: body.Temperature}
	if body.Reasoning != nil {
		request.Reasoning.Effort = strings.ToLower(strings.TrimSpace(body.Reasoning.Effort))
	}
	if body.Text != nil && body.Text.Format != nil && body.Text.Format.Type == "json_schema" {
		format := body.Text.Format
		request.Format = &provider.Format{Name: format.Name, Schema: format.Schema, Strict: format.Strict}
	}
	declared := map[string]bool{}
	for _, tool := range body.Tools {
		if tool.Type != "function" && tool.Type != "custom" {
			continue
		}
		if err := declare(declared, tool.Name); err != nil {
			return nil, "", false, err
		}
		var function map[string]any
		if tool.Type == "custom" {
			made, err := customFunction(tool.Name, tool.Description, tool.Format)
			if err != nil {
				return nil, "", false, err
			}
			function = made
			rs.custom[tool.Name] = true
		} else {
			parameters := tool.Parameters
			if parameters == nil {
				parameters = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			function = map[string]any{"name": tool.Name, "description": tool.Description, "parameters": parameters}
			if tool.Strict != nil {
				function["strict"] = *tool.Strict
			}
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
		return nil, "", false, invalid("Request requires input as a string or non-empty item array.")
	}
	names := map[string]string{}
	var thought string
	// Group consecutive assistant text, function_call and custom_tool_call items into one assistant message, which takes the reasoning
	// summarized before them.
	last := func() *sessionsv1.Message {
		message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT}
		if n := len(request.Messages); n > 0 && request.Messages[n-1].GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			message = request.Messages[n-1]
		} else {
			request.Messages = append(request.Messages, message)
		}
		if thought != "" {
			if prev := message.GetReasoning(); prev != "" {
				message.Reasoning = prev + "\n" + thought
			} else {
				message.Reasoning = thought
			}
			thought = ""
		}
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
			default:
				return nil, "", false, invalid("Unsupported message role %q; expected system, developer, user, or assistant.", it.Role)
			}
		case "reasoning":
			for _, part := range it.Summary {
				thought = strings.TrimSpace(thought + "\n" + part.Text)
			}
		case "function_call":
			names[it.CallID] = it.Name
			message := last()
			message.ToolCalls = append(message.ToolCalls, &sessionsv1.ToolCall{Id: it.CallID, Name: it.Name, Arguments: cmp.Or(it.Args, "{}")})
		case "custom_tool_call":
			var input string
			if len(it.Input) > 0 && string(it.Input) != "null" && json.Unmarshal(it.Input, &input) != nil {
				return nil, "", false, invalid("Custom tool call %q needs its input as a string.", it.CallID)
			}
			names[it.CallID] = it.Name
			message := last()
			message.ToolCalls = append(message.ToolCalls, &sessionsv1.ToolCall{Id: it.CallID, Name: it.Name, Arguments: wrapped(input)})
		case "function_call_output", "custom_tool_call_output":
			output, media, err := rs.content(it.Output)
			if err != nil {
				return nil, "", false, err
			}
			request.Messages = append(request.Messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: it.CallID,
				ToolName: names[it.CallID], Text: output, Media: media})
		default:
			return nil, "", false, invalid("Unsupported input item type %q; expected message, reasoning, function_call, custom_tool_call, function_call_output, or custom_tool_call_output.", it.Type)
		}
	}
	return request, body.Model, flag(body.Stream), nil
}

// responsesUsage formats provider.Usage as a Responses API usage object.
func responsesUsage(used *provider.Usage) map[string]any {
	if used == nil {
		return nil
	}
	in := used.Input + used.CacheRead + used.CacheWrite
	return map[string]any{"input_tokens": in, "input_tokens_details": map[string]any{"cached_tokens": used.CacheRead},
		"output_tokens": used.Output, "output_tokens_details": map[string]any{"reasoning_tokens": used.Reasoning}, "total_tokens": in + used.Output}
}

// outputs converts a provider.Response into Responses API output items, returning calls to the custom tools in custom as custom_tool_call
// items.
func outputs(response *provider.Response, custom map[string]bool) []any {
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
		if custom[call.GetName()] {
			out = append(out, map[string]any{"type": "custom_tool_call", "id": "ctc_" + strs.Random(12), "call_id": call.GetId(), "name": call.GetName(),
				"input": customInput(call.GetArguments()), "status": "completed"})
			continue
		}
		out = append(out, map[string]any{"type": "function_call", "id": "fc_" + strs.Random(12), "call_id": call.GetId(), "name": call.GetName(),
			"arguments": cmp.Or(call.GetArguments(), "{}"), "status": "completed"})
	}
	return out
}

// envelope constructs a Responses API response shell.
func envelope(id, model string, created int64, status string) map[string]any {
	return map[string]any{"id": id, "object": "response", "created_at": created, "status": status, "model": model, "output": []any{}}
}

// finished sets the terminal status and incomplete_details on a Responses body.
func finished(response *provider.Response, body map[string]any) {
	body["status"] = "completed"
	if response.FinishReason == "length" || response.FinishReason == "max_tokens" {
		body["status"], body["incomplete_details"] = "incomplete", map[string]any{"reason": "max_output_tokens"}
	}
}

func (rs *responses) answer(w http.ResponseWriter, model string, response *provider.Response) {
	body := envelope("resp_"+strs.Random(12), model, time.Now().Unix(), "completed")
	body["output"] = outputs(response, rs.custom)
	finished(response, body)
	if used := responsesUsage(response.Usage); used != nil {
		body["usage"] = used
	}
	write(w, http.StatusOK, body)
}

func (*responses) fail(w http.ResponseWriter, f *failure) {
	headed(w, f)
	write(w, f.Status, openAIError(f))
}

type responsesStream struct {
	w       http.ResponseWriter
	out     *httpx.Events
	id      string
	model   string
	created int64
	seq     int
	// Names of the custom tools whose calls stream as custom_tool_call items
	custom map[string]bool
	// Track active text and reasoning items and their output indices (-1 when not started).
	text, reasoning         string
	textAt, reasoningAt, at int
	textID, reasoningID     string
	// Ends the keepalive comments of the stream, nil until it started
	quiet func()
}

func (rs *responses) stream(w http.ResponseWriter, model string) streaming {
	return &responsesStream{w: w, id: "resp_" + strs.Random(12), model: model, created: time.Now().Unix(), custom: rs.custom, textAt: -1,
		reasoningAt: -1}
}

func (s *responsesStream) started() bool {
	return s.out != nil
}

func (s *responsesStream) start() {
	if s.out != nil {
		return
	}
	s.out = httpx.NewEvents(s.w)
	s.quiet = s.out.Keepalive(httpx.BeatEvery)
	s.send("response.created", map[string]any{"response": envelope(s.id, s.model, s.created, "in_progress")})
	s.send("response.in_progress", map[string]any{"response": envelope(s.id, s.model, s.created, "in_progress")})
}

func (s *responsesStream) stop() {
	if s.quiet != nil {
		s.quiet()
	}
}

func (s *responsesStream) send(kind string, data map[string]any) {
	s.start()
	data["type"], data["sequence_number"] = kind, s.seq
	s.seq++
	s.out.Send(kind, data)
}

func (s *responsesStream) event(event provider.StreamEvent) error {
	switch event.Kind {
	case provider.EventOpened:
		if !s.started() {
			copyLimitHeaders(s.w.Header(), event.Header)
		}
	case provider.EventReasoningDelta:
		if event.Text == "" {
			return nil
		}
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
		if event.Text == "" {
			return nil
		}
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
	s.start()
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
		at := s.at
		s.at++
		if s.custom[call.GetName()] {
			id, input := "ctc_"+strs.Random(12), customInput(call.GetArguments())
			started := map[string]any{"type": "custom_tool_call", "id": id, "call_id": call.GetId(), "name": call.GetName(), "input": "",
				"status": "in_progress"}
			s.send("response.output_item.added", map[string]any{"output_index": at, "item": started})
			if input != "" {
				s.send("response.custom_tool_call_input.delta", map[string]any{"item_id": id, "output_index": at, "delta": input})
			}
			s.send("response.custom_tool_call_input.done", map[string]any{"item_id": id, "output_index": at, "input": input})
			done := map[string]any{"type": "custom_tool_call", "id": id, "call_id": call.GetId(), "name": call.GetName(), "input": input,
				"status": "completed"}
			s.send("response.output_item.done", map[string]any{"output_index": at, "item": done})
			output = append(output, done)
			continue
		}
		id, arguments := "fc_"+strs.Random(12), cmp.Or(call.GetArguments(), "{}")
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
