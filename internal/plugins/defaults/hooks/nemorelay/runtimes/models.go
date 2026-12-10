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

	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// A wire as Relay knows it: the name the bridge picks its codec and its whole response by, and the operation its calls are named by
type wire struct {
	name, operation string
}

// wires maps each HTTP transport to its Relay wire, which uses Relay's codec when nemo_relay has a codec for it. nemo_relay has no
// Converse codec, so Converse bodies are sent unchanged
var wires = map[provider.APIMode]wire{
	provider.ModeChatCompletions:   {"openai_chat", "openai.chat_completions"},
	provider.ModeCodexResponses:    {"openai_responses", "openai.responses"},
	provider.ModeAnthropicMessages: {"anthropic_messages", "anthropic.messages"},
	provider.ModeGeminiNative:      {"gemini", "google.generate_content"},
	provider.ModeBedrockConverse:   {"converse", "aws.converse"},
}

// Operation a model request of the wire is named by in Relay, the provider's name for a wire Relay has no name of
func operation(mode, providerName string) string {
	if w, ok := wires[provider.APIMode(mode)]; ok {
		return w.operation
	}
	if providerName != "" {
		return providerName
	}
	return mode
}

// One model request on the wire through Relay: the exchange, what sends it, how its body is encoded, and what the provider answered
type exchange struct {
	host     *Host
	session  string
	exchange *transport.Exchange
	send     func(ctx context.Context, call *http.Request, body []byte) (*http.Response, error)
	encoding string
	// The provider's answer, its body read whole for a request that is not streamed. Why sending it failed
	response *http.Response
	body     []byte
	failure  error
	// Of a streamed request
	stream *pump
}

// Runs one attempt of a model request on the wire through the model pipeline of Relay: the plugins see the request through the codec of
// its wire, may change it, refuse it or answer in its place, and see and may change what comes back. A request of no session, or of a
// session whose plugins manage nothing, goes as it is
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
	w, known := wires[ex.Route.Mode]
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
	// The data use limits the content asks of whoever receives it, such as zero_retention, go with it to the plugins as they go to the provider
	// A request sent again with no request of its own, such as a keep-alive, carries those of the turn it sends again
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
		return h.streamed(ctx, f, m, child, params, direct)
	}
	defer h.land(f)
	h.mu.Lock()
	h.counts.Models++
	h.mu.Unlock()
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
		// A refusal of a request that went out all the same is none: the provider's answer stands
		<-f.done
		return m.answer()
	case out.Refused:
		h.refused("model", out.Message)
		return nil, refusal(out.Message)
	case (out.Post != "" || out.Same || none(out.Response)) && f.abandon():
		h.fellBack(id, "model", "the plugins kept the provider's own answer without sending the request")
		return direct()
	case out.Post != "":
		h.once("post:"+id, "A NeMo Relay plugin failed after the provider answered, so the provider's own answer was kept: "+out.Post)
		<-f.done
		return m.answer()
	case out.Same || none(out.Response):
		<-f.done
		return m.answer()
	case f.abandon():
		// The plugins answered in the provider's place without sending the request
		return m.inPlace(out.Response, false), nil
	}
	<-f.done
	return m.replaced(out.Response)
}

// Whether the plugins gave no answer of their own
func none(response json.RawMessage) bool {
	trimmed := bytes.TrimSpace(response)
	return len(trimmed) == 0 || string(trimmed) == "null"
}

// An answer Relay's plugins gave in the provider's place, nothing having gone out: whole JSON, or for a streamed request the pieces they
// write to it later, in the form the wire's provider streams in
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

// What a plugin's refusal of a model request is said as
func refusal(message string) error {
	return &transport.Refusal{Message: "A NeMo Relay plugin stopped this request to the model before it went out: " + strings.TrimSuffix(message, ".") +
		". Change the plugin's configuration or keep it off in /nemorelay."}
}

// The request as it goes out: the body with what plugins changed, encoded as the client encoded it, and the headers they set; the
// client's own when they changed nothing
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

// Sends the request of a model call that is not streamed as Relay's plugins leave it, under the call's own context, and reads the answer
// whole: the answer as JSON for the plugins, or the failure the bridge raises as icebath's
func (f *flight) sent(asked bridge.ModelSend) (any, error) {
	m := f.model
	if m == nil || m.stream != nil {
		return nil, callbackFailure("The call is no model request that waits for a whole answer.", nil)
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
		return nil, callbackFailure(fmt.Sprintf("The provider answered with HTTP status %d.", response.StatusCode), map[string]any{
			"status": response.StatusCode, "body": json.RawMessage(jsonOr(data))})
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, callbackFailure("The provider's answer is not JSON.", map[string]any{"status": response.StatusCode})
	}
	return map[string]any{"response": json.RawMessage(trimmed)}, nil
}

// The body as JSON when it is, otherwise as a JSON string
func jsonOr(data []byte) []byte {
	if trimmed := bytes.TrimSpace(data); json.Valid(trimmed) && len(trimmed) > 0 {
		return trimmed
	}
	quoted, _ := json.Marshal(string(data))
	return quoted
}

// The provider's own answer as the client reads it, its body read once already and handed over again. The failure of sending it when it
// was never answered
func (m *exchange) answer() (*http.Response, error) {
	if m.response == nil {
		if m.failure != nil {
			return nil, m.failure
		}
		return nil, errors.New("The model request through NeMo Relay ended without an answer.")
	}
	return m.with(m.body), nil
}

// The provider's answer with a body Relay's plugins put in its place
func (m *exchange) replaced(body json.RawMessage) (*http.Response, error) {
	if m.response == nil {
		return m.answer()
	}
	return m.with(body), nil
}

// The answer with the body given, its length said and its encoding undone
func (m *exchange) with(body []byte) *http.Response {
	return transport.Replaced(m.response, body)
}
