package transport

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// orderError reports an SSE event received before message_start.
type orderError struct{ event string }

func (e *orderError) Error() string {
	return fmt.Sprintf("Stream error: %s arrived before message_start. Resend your message.", e.event)
}

// appended returns the content block field a delta type appends to, or false for a delta type that appends to none.
func appended(kind string) (string, bool) {
	switch kind {
	case "text_delta":
		return "text", true
	case "thinking_delta":
		return "thinking", true
	case "signature_delta":
		return "signature", true
	}
	return "", false
}

// accumulator assembles a complete message from Anthropic SSE events.
type accumulator struct {
	started bool
	message map[string]any
	blocks  map[int]map[string]any
	partial map[int]*strings.Builder
	// Fallback output_tokens from message_start when message_delta omits usage.
	output any
	// Wire names for tool_use blocks truncated by the output limit, populated by finalize.
	dropped []string
}

func newAccumulator() *accumulator {
	return &accumulator{message: map[string]any{}, blocks: map[int]map[string]any{}, partial: map[int]*strings.Builder{}, output: float64(0)}
}

func index(payload map[string]any) (int, bool) {
	n, ok := payload["index"].(float64)
	return int(n), ok
}

// observe applies a single SSE event to the accumulated message.
func (a *accumulator) observe(event string, payload map[string]any) error {
	switch event {
	case "message_start":
		a.started = true
		message, _ := payload["message"].(map[string]any)
		if usage, ok := message["usage"].(map[string]any); ok {
			if out, ok := usage["output_tokens"].(float64); ok && out != 0 {
				a.output = out
			}
		} else if message != nil {
			message["usage"] = map[string]any{"input_tokens": float64(0), "output_tokens": float64(0)}
		}
		for _, k := range []string{"id", "type", "role", "model", "usage"} {
			if v, has := message[k]; has {
				a.message[k] = v
			}
		}
	case "content_block_start":
		i, ok := index(payload)
		if block, isMap := payload["content_block"].(map[string]any); ok && isMap {
			a.blocks[i] = maps.Clone(block)
		}
	case "content_block_delta":
		i, ok := index(payload)
		delta, isMap := payload["delta"].(map[string]any)
		if !ok || !isMap {
			return nil
		}
		block := a.blocks[i]
		if block == nil {
			block = map[string]any{}
			a.blocks[i] = block
		}
		kind, _ := delta["type"].(string)
		if field, ok := appended(kind); ok {
			block[field] = transport.Text(block[field]) + transport.Text(delta[field])
		} else if kind == "input_json_delta" {
			if a.partial[i] == nil {
				a.partial[i] = &strings.Builder{}
			}
			piece := transport.Text(delta["partial_json"])
			if a.partial[i].Len()+len(piece) > transport.FrameLimit {
				const msg = "The provider sent tool arguments larger than 64 MB, so the reply was stopped."
				return &transport.StreamError{Body: transport.ErrorBody(map[string]any{"message": msg}, 0), Text: msg}
			}
			a.partial[i].WriteString(piece)
		} else if kind == "citations_delta" {
			if citation, ok := delta["citation"]; ok {
				list, _ := block["citations"].([]any)
				block["citations"] = append(list, citation)
			}
		}
	case "message_delta":
		if delta, ok := payload["delta"].(map[string]any); ok {
			for _, k := range []string{"stop_reason", "stop_sequence", "stop_details"} {
				if v, has := delta[k]; has {
					a.message[k] = v
				}
			}
		}
		usage, has := payload["usage"]
		if !has || usage == nil {
			usage = map[string]any{"output_tokens": a.output}
		}
		current, curOK := a.message["usage"].(map[string]any)
		incoming, inOK := usage.(map[string]any)
		if !curOK || !inOK {
			a.message["usage"] = usage
			return nil
		}
		merged := maps.Clone(current)
		for k, v := range incoming {
			if v != nil || k == "output_tokens" {
				merged[k] = v
			}
		}
		a.message["usage"] = merged
	}
	return nil
}

// inputError reports malformed JSON in a streamed tool_use input.
type inputError struct {
	name, detail string
}

func (e *inputError) Error() string {
	return fmt.Sprintf("expected value at line 1 column 1: tool_use %q input is not valid JSON (%s)", e.name, e.detail)
}

// finalize assembles the final message. When strict is true, invalid JSON tool inputs return an error. When strict is false,
// the reply hit the output limit, so every tool_use block is kept (with repaired JSON if valid, or empty JSON if not) and
// truncated blocks are recorded in dropped.
func (a *accumulator) finalize(strict bool) (map[string]any, error) {
	var failure error
	a.dropped = nil
	indexes := slices.Sorted(maps.Keys(a.blocks))
	blocks := make([]any, 0, len(indexes))
	for at, i := range indexes {
		block := maps.Clone(a.blocks[i])
		if partial := a.partial[i]; partial != nil {
			if raw := partial.String(); strings.TrimSpace(raw) != "" {
				var decoded any = map[string]any{}
				name := transport.Text(block["name"])
				if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
					switch {
					case strict:
						if failure == nil {
							failure = &inputError{name: name, detail: err.Error()}
						}
						decoded = map[string]any{}
					case block["type"] != "tool_use":
						// A provider-run tool call cut at the output limit never ran, so no result block pairs with it on replay.
						continue
					default:
						if repaired := transport.RepairArguments(raw, name); repaired != "{}" && json.Unmarshal([]byte(repaired), &decoded) == nil {
							transport.Exact([]byte(repaired), &decoded)
						} else {
							decoded = map[string]any{}
						}
						// Blocks are written in order, so the output limit can only have cut the last one.
						if at == len(indexes)-1 {
							a.dropped = append(a.dropped, name)
						}
					}
				} else {
					transport.Exact([]byte(raw), &decoded)
				}
				block["input"] = decoded
			} else if existing, ok := block["input"].(map[string]any); !ok || len(existing) == 0 {
				block["input"] = map[string]any{}
			}
		} else if block["type"] == "tool_use" && block["input"] == nil {
			block["input"] = map[string]any{}
		}
		blocks = append(blocks, block)
	}
	out := maps.Clone(a.message)
	out["content"] = blocks
	return out, failure
}

// stream tracks state for an active SSE response.
type stream struct {
	c      *client
	p      *prepared
	fn     provider.StreamFunc
	acc    *accumulator
	header http.Header
	status int

	tools, sawEvent, sawStop bool
	// Track in-progress and completed tool_use block indices.
	writing map[int]bool
	whole   int
	// Whether any text or reasoning delta has been emitted.
	delivered bool
	first     time.Time
}

func (s *stream) emit(kind provider.EventKind, text string) error {
	if s.fn == nil {
		return nil
	}
	if err := s.fn(provider.StreamEvent{Kind: kind, Text: text}); err != nil {
		return &stopped{err}
	}
	return nil
}

// stopped wraps an error returned by the stream consumer.
type stopped struct{ err error }

func (e *stopped) Error() string { return e.err.Error() }

func (e *stopped) Unwrap() error { return e.err }

// frame processes a single SSE frame, returning whether it produced output, whether to stop, and any error.
func (s *stream) frame(f *transport.Frame) (bool, bool, error) {
	if f.Empty() || f.Event == "ping" {
		return false, false, nil
	}
	if strings.TrimSpace(f.Data) == "" {
		if f.Event == "" {
			return false, false, nil
		}
		return false, false, transport.FrameError("", s.header)
	}
	var payload map[string]any
	if json.Unmarshal([]byte(f.Data), &payload) != nil {
		return false, false, transport.FrameError(f.Data, s.header)
	}
	transport.ExactFields(payload, []byte(f.Data), "input")
	event := f.Event
	if event == "" {
		event, _ = payload["type"].(string)
	}
	if event == "ping" {
		return false, false, nil
	}
	if s.first.IsZero() {
		s.first = time.Now()
	}
	if err := s.emit(provider.EventActivity, "receiving the reply"); err != nil {
		return true, true, err
	}
	stop, err := s.event(event, payload, f.Data)
	return true, stop, err
}

// event applies a parsed SSE event, emits deltas, and returns true on message_stop.
func (s *stream) event(event string, payload map[string]any, raw string) (bool, error) {
	s.sawEvent = true
	if !s.acc.started && event != "message_start" && event != "error" {
		return true, &orderError{event: event}
	}
	switch event {
	case "error":
		inner, ok := payload["error"].(map[string]any)
		if !ok {
			inner = map[string]any{}
			if payload["error"] != nil {
				inner["message"] = fmt.Sprint(payload["error"])
			}
		}
		status := transport.PayloadStatus(payload)
		return true, &transport.StreamError{Status: status, Body: transport.ErrorBody(inner, status), Text: raw, Header: s.header}
	case "message_stop":
		s.sawStop = true
		return true, nil
	case "content_block_start":
		if err := s.acc.observe(event, payload); err != nil {
			if streamErr, ok := err.(*transport.StreamError); ok && streamErr.Header == nil {
				streamErr.Header = s.header
			}
			return true, err
		}
		if block, _ := payload["content_block"].(map[string]any); block["type"] == "tool_use" {
			s.tools = true
			if i, ok := index(payload); ok {
				s.writing[i] = true
			}
			if name := s.p.inbound(transport.Text(block["name"])); name != "" {
				if err := s.emit(provider.EventToolStart, name); err != nil {
					return true, err
				}
			}
		}
		return false, nil
	case "content_block_delta":
		if err := s.acc.observe(event, payload); err != nil {
			if streamErr, ok := err.(*transport.StreamError); ok && streamErr.Header == nil {
				streamErr.Header = s.header
			}
			return true, err
		}
		delta, _ := payload["delta"].(map[string]any)
		switch delta["type"] {
		case "text_delta":
			piece := transport.Text(delta["text"])
			if piece != "" && !s.tools {
				s.delivered = true
				if err := s.emit(provider.EventTextDelta, piece); err != nil {
					return true, err
				}
			}
		case "thinking_delta":
			if piece := transport.Text(delta["thinking"]); piece != "" {
				s.delivered = true
				if err := s.emit(provider.EventReasoningDelta, piece); err != nil {
					return true, err
				}
			}
		}
		return false, nil
	case "content_block_stop":
		if i, ok := index(payload); ok && s.writing[i] {
			delete(s.writing, i)
			s.whole++
		}
	}
	if err := s.acc.observe(event, payload); err != nil {
		if streamErr, ok := err.(*transport.StreamError); ok && streamErr.Header == nil {
			streamErr.Header = s.header
		}
		return true, err
	}
	return false, nil
}

// finish finalizes the streamed message, rejecting incomplete or empty streams.
func (s *stream) finish() (*provider.Response, error) {
	if !s.sawEvent {
		return nil, s.p.refused.Empty("The provider sent back an empty reply. Resend your message.", nil)
	}
	if s.acc.message["stop_reason"] == nil && (!s.sawStop || len(s.writing) > 0) {
		return nil, s.p.refused.Closed()
	}
	// A reply that ended at the output limit keeps the tool call it was writing, so the caller sees a cut call and not a cut text.
	message, err := s.acc.finalize(finishes()[transport.Text(s.acc.message["stop_reason"])] != "length")
	if err != nil {
		s.c.r.buffer.Store(s.c.key(), true)
		return nil, s.p.refused.Empty(err.Error(), err)
	}
	content, _ := message["content"].([]any)
	if message["stop_reason"] == nil {
		if len(content) == 0 {
			return nil, s.p.refused.Empty("The provider sent back an incomplete empty reply. Resend your message.", nil)
		}
		// Infer tool_use stop_reason when complete tool calls arrived without one.
		if hasKind(content, []string{"tool_use"}) {
			message["stop_reason"] = "tool_use"
		}
	}
	response, err := s.c.normalize(s.p, message, s.header, s.status)
	if err != nil || len(s.acc.dropped) == 0 {
		return response, err
	}
	names := make([]string, len(s.acc.dropped))
	for i, name := range s.acc.dropped {
		names[i] = s.p.inbound(name)
	}
	response.Cut = &provider.Cut{Dropped: names}
	return response, nil
}
