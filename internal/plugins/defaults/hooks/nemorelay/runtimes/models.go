package runtimes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// wire identifies a Relay transport codec and operation name.
type wire struct {
	name, operation string
}

// wires maps HTTP transport modes to Relay wire names, built on first use. Converse bodies pass through without a dedicated codec.
var wires = sync.OnceValue(func() map[provider.APIMode]wire {
	return map[provider.APIMode]wire{
		provider.ModeChatCompletions:   {"openai_chat", "openai.chat_completions"},
		provider.ModeCodexResponses:    {"openai_responses", "openai.responses"},
		provider.ModeAnthropicMessages: {"anthropic_messages", "anthropic.messages"},
		provider.ModeGeminiNative:      {"gemini", "google.generate_content"},
		provider.ModeBedrockConverse:   {"converse", "aws.converse"},
	}
})

// operation returns the Relay operation name for mode, falling back to providerName or mode.
func operation(mode, providerName string) string {
	if w, ok := wires()[provider.APIMode(mode)]; ok {
		return w.operation
	}
	if providerName != "" {
		return providerName
	}
	return mode
}

// exchange tracks a single wire-level model request routed through Relay.
type exchange struct {
	host     *Host
	session  string
	exchange *transport.Exchange
	send     func(ctx context.Context, call *http.Request, body []byte) (*http.Response, error)
	encoding string
	// Buffered provider response for non-streaming requests, or send failure.
	response *http.Response
	body     []byte
	failure  error
	// Stream state for streaming requests.
	stream *pump
}

// Exchange routes a model request through the Relay pipeline so plugins can inspect, modify, refuse, or replace it.
func (r *Runtimes) Exchange(ctx context.Context, ex *transport.Exchange, send func(ctx context.Context, call *http.Request, body []byte) (*http.Response,
	error)) (*http.Response, error) {
	direct := func() (*http.Response, error) { return send(ctx, ex.Call, ex.Body) }
	cfg := r.config
	if ex.Request != nil && ex.Request.Config != nil {
		cfg = ex.Request.Config
	}
	h := r.Of(cfg)
	turn := hooks.TurnOf(ctx)
	id := turn.Session
	if id == "" && ex.Request != nil {
		id = ex.Request.SessionID
	}
	w, known := wires()[ex.Route.Mode]
	if h == nil || id == "" || !known {
		return direct()
	}
	content, encoding, ok := transport.Decoded(ex.Call, ex.Body)
	if !ok {
		return direct()
	}
	child, _ := h.managing(ctx, id, turn.ID)
	if child == nil {
		return direct()
	}
	h.exchanged(id, turn.Request)
	role := "primary"
	if turn.Helper != "" {
		role = "auxiliary:" + turn.Helper
	}
	model := ex.Route.Model
	if ex.Request != nil && ex.Request.Model != "" {
		model = ex.Request.Model
	}
	f := h.fly(ctx)
	m := &exchange{host: h, session: id, exchange: ex, send: send, encoding: encoding}
	f.model = m
	params := bridge.ModelExecute{Exec: f.id, Session: id, Turn: turn.ID, Request: turn.Request, Operation: w.operation, Wire: w.name, Model: model,
		Headers: transport.Visible(ex.Call.Header), Content: content, Metadata: map[string]any{"api_mode": string(ex.Route.Mode), "icebath.provider": ex.Route.Provider,
			"call_role": role, "api_request_id": turn.Request, "auxiliary_task": turn.Helper, "task_id": turn.Task, "turn_id": turn.ID}}
	// Forward data-use restrictions (such as zero_retention) to plugins. Retries without an explicit request inherit the turn's restrictions.
	uses := turn.DataUse
	if ex.Request != nil {
		uses = ex.Request.DataUse
	}
	if len(uses) > 0 {
		params.Metadata["data_use"] = uses
	}
	if ex.Stream {
		h.mu.Lock()
		h.counts.Streams++
		h.mu.Unlock()
		h.moved()
		return h.streamed(ctx, f, m, child, params, direct)
	}
	defer h.land(f)
	h.mu.Lock()
	h.counts.Models++
	h.mu.Unlock()
	h.moved()
	var out bridge.ModelExecuted
	why, err := h.await(ctx, f, child, func(ctx context.Context) error { return child.Call(ctx, bridge.MethodModelExecute, params, &out) })
	switch {
	case why != "":
		h.fellBack(id, "model", why)
		if f.begun() {
			<-f.done
			return m.answer()
		}
		return direct()
	case err != nil && ctx.Err() != nil:
		if f.begun() {
			<-f.done
			return m.answer()
		}
		return nil, ctx.Err()
	case err != nil:
		if f.begun() {
			<-f.done
			return m.answer()
		}
		h.fellBack(id, "model", gaveUp(strings.TrimSuffix(err.Error(), ".")))
		return direct()
	case out.Refused && !f.abandon():
		// Ignore late refusals after the request already went out.
		<-f.done
		return m.answer()
	case out.Refused:
		h.refused("model", out.Message)
		return nil, refusal(out.Message)
	case (out.Post != "" || out.Same || none(out.Response)) && f.abandon():
		h.fellBack(id, "model", "plugins returned the provider response without sending the request")
		return direct()
	case out.Post != "":
		h.once("post:"+id, "A NeMo Relay plugin failed after the provider responded, so the provider response was used: "+out.Post)
		<-f.done
		return m.answer()
	case out.Same || none(out.Response):
		<-f.done
		return m.answer()
	case f.abandon():
		// Plugins returned a synthetic response without sending the upstream request.
		return m.inPlace(out.Response, false), nil
	}
	<-f.done
	return m.replaced(out.Response)
}

// none reports whether response is empty or JSON null.
func none(response json.RawMessage) bool {
	trimmed := bytes.TrimSpace(response)
	return len(trimmed) == 0 || string(trimmed) == "null"
}

// inPlace builds a synthetic 200 OK HTTP response for plugin-generated output.
func (m *exchange) inPlace(body []byte, stream bool) *http.Response {
	kind := "application/json"
	switch {
	case stream && m.exchange.Route.Mode == provider.ModeBedrockConverse:
		kind = "application/vnd.amazon.eventstream"
	case stream:
		kind = "text/event-stream"
	}
	return &http.Response{Status: "200 OK", StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {kind}, "Content-Length": {strconv.Itoa(len(body))}}, ContentLength: int64(len(body)),
		Body: io.NopCloser(bytes.NewReader(body)), Request: m.exchange.Call}
}

// refusal formats a plugin refusal error for a blocked model request.
func refusal(message string) error {
	return &transport.Refusal{Message: "A NeMo Relay plugin blocked this model request: " + strings.TrimSuffix(message, ".") +
		". Update the plugin configuration or disable it in /nemorelay."}
}

// outgoing applies plugin-modified content and non-withheld headers to the outgoing HTTP request.
func (m *exchange) outgoing(ctx context.Context, asked bridge.ModelSend) (*http.Request, []byte, error) {
	call, body := m.exchange.Call, m.exchange.Body
	if len(asked.Content) > 0 && string(asked.Content) != "null" {
		rewritten, err := transport.Encoded(asked.Content, m.encoding)
		if err != nil {
			return nil, nil, err
		}
		body = rewritten
	}
	if len(asked.Headers) > 0 {
		call = call.Clone(ctx)
		for name, value := range asked.Headers {
			if !transport.Withheld(name) {
				call.Header.Set(name, value)
			}
		}
	}
	return call, body, nil
}

// sent executes a non-streaming model request for the bridge and returns the JSON response.
func (f *flight) sent(asked bridge.ModelSend) (any, error) {
	m := f.model
	if m == nil || m.stream != nil {
		return nil, callbackFailure("This call is not a non-streaming model request.", nil)
	}
	if refused := f.begin(); refused != nil {
		return nil, refused
	}
	defer f.finish()
	call, body, err := m.outgoing(f.ctx, asked)
	if err != nil {
		m.failure = err
		return nil, callbackFailure(err.Error(), nil)
	}
	response, err := m.send(f.ctx, call, body)
	if err != nil {
		m.failure = err
		return nil, callbackFailure(err.Error(), map[string]any{"phase": "send"})
	}
	data, err := transport.ReadBody(response)
	response.Body.Close()
	m.response, m.body = response, data
	if err != nil {
		m.failure = err
		return nil, callbackFailure(err.Error(), map[string]any{"phase": "read"})
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, callbackFailure(fmt.Sprintf("Provider returned HTTP status %d.", response.StatusCode), map[string]any{
			"status": response.StatusCode, "body": json.RawMessage(jsonOr(data))})
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, callbackFailure("Provider response is not valid JSON.", map[string]any{"status": response.StatusCode})
	}
	return map[string]any{"response": json.RawMessage(trimmed)}, nil
}

// jsonOr returns data as raw JSON if valid, or encodes it as a JSON string.
func jsonOr(data []byte) []byte {
	if trimmed := bytes.TrimSpace(data); json.Valid(trimmed) && len(trimmed) > 0 {
		return trimmed
	}
	quoted, _ := json.Marshal(string(data))
	return quoted
}

// answer returns the buffered HTTP response or error from the upstream provider.
func (m *exchange) answer() (*http.Response, error) {
	if m.response == nil {
		if m.failure != nil {
			return nil, m.failure
		}
		return nil, errors.New("The NeMo Relay model request completed without a response.")
	}
	return m.with(m.body), nil
}

// replaced returns the upstream HTTP response with a plugin-supplied body.
func (m *exchange) replaced(body json.RawMessage) (*http.Response, error) {
	if m.response == nil {
		return m.answer()
	}
	return m.with(body), nil
}

// with wraps body in a copy of the provider HTTP response.
func (m *exchange) with(body []byte) *http.Response {
	return transport.Replaced(m.response, body)
}
