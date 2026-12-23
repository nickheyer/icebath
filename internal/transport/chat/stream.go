package chat

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// Placeholder returned by some upstream routers after a connection timeout.
const routerShim = "Connect timeout, please try again later."

// Stream tracks the state of one streamed chat completions response.
type Stream struct {
	b      *Builder
	route  provider.Route
	p      *prepared
	fn     provider.StreamFunc
	header http.Header
	status int

	content, reasoning, display, refusal []string
	// Buffered prefix deltas checked for inline relay errors or router timeout placeholders before emitting.
	pending   []string
	details   []map[string]any
	calls     *Accumulator
	signature string
	// Provider-declared opaque and reasoning text fields accumulated during streaming.
	fields map[string]string
	texts  map[string][]string
	reason string
	usage  map[string]any
	tier   string
	model  string
	// Upstream response ID and serving provider name from the first chunk that includes them.
	id, upstream string

	// Extracts inline reasoning blocks when text arrives alongside tool calls.
	scrub *transport.Scrubber
	// True once native reasoning fields arrived, avoiding duplicate inline reasoning extraction.
	native bool
	// True once any output reached the stream consumer.
	delivered bool

	first time.Time
	// Latest prompt processing progress payload and rate-limiting timestamps.
	progress           map[string]any
	progressAt, showed time.Time
	waiting            bool
	started            time.Time
	// Prompt-reading timer and listener hooks (nil when disabled).
	reading *transport.ReadingClock
	watch   *transport.Watch
	hear    func(time.Duration)
}

func newStream(b *Builder, route provider.Route, p *prepared, fn provider.StreamFunc, response *http.Response) *Stream {
	started := time.Now()
	return &Stream{b: b, route: route, p: p, fn: fn, header: response.Header.Clone(), status: response.StatusCode, calls: NewAccumulator(),
		fields: map[string]string{}, texts: map[string][]string{}, scrub: transport.NewScrubber(), started: started,
		reading: transport.NewReadingClock(started)}
}

// Delivered reports whether any output has been emitted to the stream consumer.
func (s *Stream) Delivered() bool {
	return s.delivered
}

// stopped wraps an error returned by the stream consumer to distinguish consumer aborts from transport errors.
type stopped struct {
	err error
}

func (e *stopped) Error() string { return e.err.Error() }

func (e *stopped) Unwrap() error { return e.err }

func (s *Stream) emit(kind provider.EventKind, text string) error {
	if s.fn == nil {
		return nil
	}
	if err := s.fn(provider.StreamEvent{Kind: kind, Text: text}); err != nil {
		return &stopped{err}
	}
	return nil
}

// Frame processes one SSE frame and returns whether output arrived, whether reading should stop, and any error.
func (s *Stream) Frame(f *transport.Frame) (bool, bool, error) {
	if f.Empty() || !f.HasData {
		return false, false, nil
	}
	if strings.HasPrefix(f.Data, "[DONE]") {
		return false, true, nil
	}
	if strings.TrimSpace(f.Data) == "" {
		// An error event without details is a provider error like any other stream error, not an empty frame from a server that cannot
		// stream, so it keeps the generic stream error code and never switches the session to non-streaming requests.
		if strings.EqualFold(f.Event, "error") {
			const msg = "The provider sent a streaming error event without details."
			return false, false, &transport.StreamError{Body: transport.ErrorBody(map[string]any{"message": msg}, 0), Text: msg,
				Header: s.header}
		}
		return false, false, nil
	}
	var chunk map[string]any
	if json.Unmarshal([]byte(f.Data), &chunk) != nil {
		return false, false, transport.FrameError(f.Data, s.header)
	}
	if object := chunk["error"]; !Empty(object) {
		inner, isObject := object.(map[string]any)
		if isObject && len(inner) == 0 {
			return false, false, nil
		}
		if !isObject {
			inner = map[string]any{"message": fmt.Sprint(object)}
		}
		status := transport.PayloadStatus(chunk)
		if status == 0 {
			status = f.Status
		}
		return false, false, &transport.StreamError{Status: status, Body: transport.ErrorBody(inner, status), Text: f.Data, Header: s.header}
	}
	if _, choices := chunk["choices"]; f.Event != "" && f.Event != "error" && !strings.HasPrefix(f.Event, "response.") &&
		!strings.HasPrefix(f.Event, "transcript.") && !choices {
		return false, false, nil
	}
	now := time.Now()
	if s.p.progress {
		if progress := promptProgress(chunk); progress != nil {
			s.progress, s.progressAt = progress, now
			if spent, read := s.reading.Tick(progress, now); read {
				if s.watch != nil {
					s.watch.Read(spent)
				}
				if s.hear != nil {
					s.hear(spent)
				}
			}
			return true, false, s.showProgress(now)
		}
	}
	if s.first.IsZero() {
		s.first = now
		if s.waiting {
			s.waiting = false
			if err := s.emit(provider.EventWait, ""); err != nil {
				return true, true, err
			}
		}
	}
	if err := s.emit(provider.EventActivity, "receiving reply"); err != nil {
		return true, true, err
	}
	stop, err := s.chunk(chunk)
	return true, stop, err
}

// Delta keys indicating the chunk contains model output.
var outputFields = []string{"content", "tool_calls", "reasoning_content", "reasoning", "refusal"}

// promptProgress returns the prompt_progress payload if the chunk contains no model output or finish_reason.
func promptProgress(chunk map[string]any) map[string]any {
	progress, ok := chunk["prompt_progress"].(map[string]any)
	if !ok {
		return nil
	}
	choices, _ := chunk["choices"].([]any)
	for _, c := range choices {
		choice, _ := c.(map[string]any)
		if choice == nil {
			continue
		}
		if config.Truthy(choice["finish_reason"]) {
			return nil
		}
		delta, _ := choice["delta"].(map[string]any)
		for _, field := range outputFields {
			if config.Truthy(delta[field]) {
				return nil
			}
		}
	}
	return progress
}

// showProgress emits a prompt-processing progress update at most once per second before the first token.
func (s *Stream) showProgress(now time.Time) error {
	if !s.first.IsZero() || now.Sub(s.progressAt) > time.Minute || now.Sub(s.showed) < time.Second {
		return nil
	}
	s.showed, s.waiting = now, true
	text := "⚙ processing prompt"
	if percent, ok := transport.ProgressPercent(s.progress); ok {
		text = fmt.Sprintf("⚙ processing prompt, %d%%", percent)
	}
	return s.emit(provider.EventWait, text)
}

// text emits a visible text delta and marks the stream as having delivered output.
func (s *Stream) text(text string) error {
	if text == "" {
		return nil
	}
	s.delivered = true
	return s.emit(provider.EventTextDelta, text)
}

// suppressed feeds text alongside tool calls to extract inline reasoning blocks without emitting visible text.
func (s *Stream) suppressed(text string) error {
	s.scrub.Feed(text)
	if hidden := s.scrub.Hidden(); hidden != "" && !s.native {
		s.delivered = true
		return s.emit(provider.EventReasoningDelta, hidden)
	}
	return nil
}

func (s *Stream) flush() error {
	pending := s.pending
	s.pending = nil
	for _, text := range pending {
		var err error
		if s.calls.Len() > 0 {
			err = s.suppressed(text)
		} else {
			err = s.text(text)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// finishOf normalizes provider finish_reason values to standard OpenAI finish reasons.
func finishOf(v any) string {
	var text string
	switch f := v.(type) {
	case string:
		text = f
	case float64:
		text = strconv.FormatInt(int64(f), 10)
	}
	text = strings.ToLower(text)
	switch text {
	case "max_tokens":
		return "length"
	case "end":
		return "stop"
	case "function_call":
		return "tool_calls"
	}
	return text
}

// choiceless processes usage, finish flags, and in-stream errors on chunks without choices.
func (s *Stream) choiceless(chunk map[string]any) error {
	if usage, ok := chunk["usage"].(map[string]any); ok && len(usage) > 0 {
		s.usage = usage
	}
	kind, message := chunk["error_type"], chunk["error_message"]
	if !Empty(kind) || !Empty(message) {
		status := transport.PayloadStatus(map[string]any{"code": kind, "message": message})
		if status == 0 {
			status = transport.StatusOf(kind)
		}
		code, _ := kind.(string)
		code = cmp.Or(code, "provider_in_stream_error")
		text, _ := message.(string)
		if text == "" {
			raw, _ := json.Marshal(chunk)
			text = string(raw)
		}
		return &transport.StreamError{Status: status, Body: transport.ErrorBody(map[string]any{"code": code, "message": text}, status),
			Text: fmt.Sprintf("%v: %v", kind, message), Header: s.header}
	}
	switch last := chunk["lastOne"].(type) {
	case bool:
		if last && s.reason == "" {
			s.reason = "stop"
		}
	case float64:
		if last == 1 && s.reason == "" {
			s.reason = "stop"
		}
	case string:
		if last == "true" && s.reason == "" {
			s.reason = "stop"
		}
	}
	return nil
}

// feedTool feeds one ToolDelta into the accumulator and emits EventToolStart on first sight.
func (s *Stream) feedTool(td ToolDelta) error {
	name, _, err := s.calls.Feed(td)
	if err != nil {
		if streamErr, ok := err.(*transport.StreamError); ok && streamErr.Header == nil {
			streamErr.Header = s.header
		}
		return err
	}
	if name != "" {
		if err := s.emit(provider.EventToolStart, s.p.unaliased(name)); err != nil {
			return err
		}
	}
	return nil
}

// chunk folds one parsed SSE chunk and any typed tool deltas into response state, reporting whether streaming must stop.
func (s *Stream) chunk(chunk map[string]any, typed ...ToolDelta) (bool, error) {
	if chunk != nil {
		if model, _ := chunk["model"].(string); model != "" {
			s.model = model
		}
		if id, _ := chunk["id"].(string); id != "" && s.id == "" {
			s.id = id
		}
		if name, _ := chunk["provider"].(string); name != "" && s.upstream == "" {
			s.upstream = name
		}
		if tier, _ := chunk["service_tier"].(string); tier != "" {
			s.tier = strings.ToLower(tier)
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			if err := s.choiceless(chunk); err != nil {
				return false, err
			}
		} else if choice, _ := choices[0].(map[string]any); choice != nil {
			if finish := finishOf(choice["finish_reason"]); finish != "" {
				s.reason = finish
			}
			if usage, ok := chunk["usage"].(map[string]any); ok && len(usage) > 0 {
				s.usage = usage
			}
			if delta, _ := choice["delta"].(map[string]any); delta != nil {
				// Read reasoning from reasoning_content or reasoning, flattening structured content if present.
				value := delta[reasoningContent]
				if !config.Truthy(value) {
					value = delta[reasoningField]
				}
				reasoning := ""
				if config.Truthy(value) {
					reasoning = flatten(value)
				}
				if signature := thoughtSignature(delta["extra_content"]); signature != "" {
					s.signature = signature
				}
				for _, key := range s.p.opaque {
					if value, ok := delta[key].(string); ok && value != "" {
						s.fields[key] = value
					}
				}
				for _, key := range s.p.texts {
					if value, ok := delta[key].(string); ok && value != "" {
						s.texts[key] = append(s.texts[key], value)
						reasoning = cmp.Or(reasoning, value)
					}
				}
				if reasoning != "" {
					reasoning = Separated(last(s.reasoning), reasoning)
					s.reasoning = append(s.reasoning, reasoning)
				}
				var parts []string
				if entries, ok := delta[reasoningDetails].([]any); ok {
					for _, detail := range entries {
						parts = append(parts, DetailText(detail))
						s.details = AppendDetail(s.details, detail)
					}
				}
				detail := strings.Join(parts, "")
				if detail != "" {
					detail = Separated(last(s.display), detail)
					s.display = append(s.display, detail)
				}
				if shown := cmp.Or(detail, reasoning); shown != "" {
					s.native, s.delivered = true, true
					if err := s.emit(provider.EventReasoningDelta, shown); err != nil {
						return true, err
					}
				}
				if refusal, ok := delta["refusal"].(string); ok && refusal != "" {
					s.refusal = append(s.refusal, refusal)
				}
				if text := flatten(delta["content"]); text != "" {
					s.content = append(s.content, text)
					switch {
					case s.calls.Len() > 0:
						if err := s.suppressed(text); err != nil {
							return true, err
						}
					case len(s.pending) > 0 || transport.MaybeEvents(text) || !s.delivered && shimFollows(strings.Join(s.content, "")):
						s.pending = append(s.pending, text)
						held := strings.Join(s.pending, "")
						if !transport.MaybeEvents(held) && !shimFollows(held) {
							if err := s.flush(); err != nil {
								return true, err
							}
						}
					default:
						if err := s.text(text); err != nil {
							return true, err
						}
					}
				}
				if calls, ok := delta["tool_calls"].([]any); ok && len(calls) > 0 {
					if err := s.flush(); err != nil {
						return true, err
					}
					for _, raw := range calls {
						call, _ := raw.(map[string]any)
						if call == nil {
							continue
						}
						if err := s.feedTool(ParseToolDelta(call)); err != nil {
							return true, err
						}
					}
				}
			}
		}
	}
	if len(typed) > 0 {
		if err := s.flush(); err != nil {
			return true, err
		}
		for _, td := range typed {
			if err := s.feedTool(td); err != nil {
				return true, err
			}
		}
	}
	return false, nil
}

func last(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	return parts[len(parts)-1]
}

// shimFollows reports whether buffered text still matches a prefix of routerShim.
func shimFollows(text string) bool {
	return text != "" && strings.HasPrefix(routerShim, strings.TrimLeft(text, " \t\r\n"))
}

// Content block types that contain non-text media.
var mediaParts = []string{"image", "image_url", "input_image", "audio", "input_audio"}

// flatten extracts concatenated text from string, slice, or structured content payloads.
func flatten(content any) string {
	switch c := content.(type) {
	case nil:
		return ""
	case string:
		return c
	case []any:
		var parts []string
		for _, part := range c {
			if text := partText(part); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "")
	}
	if text := partText(content); text != "" {
		return text
	}
	raw, _ := json.Marshal(content)
	return string(raw)
}

func partText(part any) string {
	switch p := part.(type) {
	case string:
		return p
	case map[string]any:
		kind, _ := p["type"].(string)
		for _, media := range mediaParts {
			if strings.EqualFold(strings.TrimSpace(kind), media) {
				return ""
			}
		}
		for _, key := range []string{"text", "content", "input_text", "output_text", "summary_text"} {
			if text, ok := p[key].(string); ok {
				return text
			}
		}
	}
	return ""
}

// assembled returns accumulated tool calls and reports whether any call has incomplete or truncated arguments.
func (s *Stream) assembled() ([]map[string]any, bool) {
	calls := s.calls.Calls()
	var out []map[string]any
	truncated := false
	for _, slot := range s.calls.Slots() {
		call := calls[slot]
		arguments := call.Arguments
		name := cmp.Or(call.Name, "?")
		if strings.TrimSpace(arguments) != "" {
			if !json.Valid([]byte(arguments)) {
				if s.reason == "" {
					truncated = true
				} else if repaired := transport.RepairArguments(arguments, name); repaired != "{}" {
					arguments = repaired
				} else {
					truncated = true
				}
			}
			if s.reason == "" && transport.Repetitive(arguments) {
				log.Warn().Msgf("Tool call '%s' has repetitive arguments without a finish_reason, so it is treated as dropped.", name)
				truncated = true
			}
		} else if s.reason == "" {
			truncated = true
		}
		function := map[string]any{"name": call.Name, "arguments": arguments}
		if call.Signature != "" {
			function["thought_signature"] = call.Signature
		}
		entry := map[string]any{"id": call.ID, "type": "function", "function": function}
		if call.Extra != nil {
			entry["extra_content"] = call.Extra
		}
		out = append(out, entry)
	}
	return out, truncated
}

// Finish finalizes the stream into a response, returning a premature-close error if the stream ended without finish_reason or usage.
func (s *Stream) Finish() (*provider.Response, error) {
	content := strings.Join(s.content, "")
	reasoning := strings.Join(s.reasoning, "")
	if reasoning == "" && content != "" {
		reasoning = transport.InlineReasoning(content)
	}
	calls, truncated := s.assembled()
	if s.reason == "" && len(s.content) == 0 && len(s.reasoning) == 0 && len(s.refusal) == 0 && s.calls.Len() == 0 {
		return nil, s.p.refused.Empty("Provider returned an incomplete empty response, likely due to a server error. Please try again.", nil)
	}
	model := cmp.Or(s.model, s.p.request.Model)
	if truncated && s.reason == "" {
		var dropped []string
		for _, slot := range s.calls.Slots() {
			dropped = append(dropped, cmp.Or(s.calls.calls[slot].Name, "?"))
		}
		log.Warn().Msgf("Stream ended cleanly without finish_reason while tool call arguments were incomplete (tools=%v), "+
			"treating as premature close rather than token-limit truncation.", dropped)
		return s.closed()
	}
	if s.reason == "" && (len(s.content) > 0 || len(s.reasoning) > 0) && s.calls.Len() == 0 && s.usage == nil {
		log.Warn().Msg("Stream ended cleanly without finish_reason after delivering text and without tool calls, treating as premature close.")
		return s.closed()
	}
	effective := s.reason
	switch {
	case truncated:
		effective = "length"
	case effective == "":
		effective = "stop"
	}
	if failure := transport.TextError(content, effective, s.header); failure != nil {
		return nil, failure
	}
	message := map[string]any{"role": "assistant"}
	if content != "" {
		message["content"] = content
	}
	if len(calls) > 0 {
		list := make([]any, len(calls))
		for i, call := range calls {
			list[i] = call
		}
		message["tool_calls"] = list
	}
	if reasoning != "" {
		message[reasoningContent] = reasoning
	}
	if refusal := strings.Join(s.refusal, ""); refusal != "" {
		message["refusal"] = refusal
	}
	if len(s.details) > 0 {
		list := make([]any, len(s.details))
		for i, detail := range s.details {
			list[i] = detail
		}
		message[reasoningDetails] = list
	}
	if s.signature != "" {
		message["extra_content"] = map[string]any{"google": map[string]any{"thought_signature": s.signature}}
	}
	for key, value := range s.fields {
		message[key] = value
	}
	for key, parts := range s.texts {
		message[key] = strings.Join(parts, "")
	}
	payload := map[string]any{"model": model, "service_tier": s.tier,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": effective}}}
	if s.usage != nil {
		payload["usage"] = s.usage
	}
	if s.id != "" {
		payload["id"] = s.id
	}
	if s.upstream != "" {
		payload["provider"] = s.upstream
	}
	if !shim(content, len(calls), s.usage) {
		if err := s.flush(); err != nil {
			return nil, err
		}
	}
	return s.b.reply(s.route, s.p, payload, s.header, s.status)
}

// closed flushes buffered text and returns a premature stream-close error.
func (s *Stream) closed() (*provider.Response, error) {
	if err := s.flush(); err != nil {
		return nil, err
	}
	return nil, s.p.refused.Closed()
}
