package transport

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// fieldOutputCap is the Responses request field that caps output tokens.
const fieldOutputCap = "max_output_tokens"

// Bounds reports whether the request can be retried with an output token cap. It excludes ChatGPT's Codex backend, which rejects max_output_tokens.
func (c *client) Bounds(sent *provider.Sent, cap int) bool {
	if sent == nil || sent.Mode != c.route.Mode || cap < 1 {
		return false
	}
	if _, ok := asSent(sent.Body); !ok {
		return false
	}
	spec, hosted := c.kinds(c.r.config)
	return !c.backend(spec, hosted)
}

// Replay resends the recorded request non-streaming with max_output_tokens set to cap and parses the full response. Returns ErrUnbounded if the model refuses max_output_tokens.
func (c *client) Replay(ctx context.Context, sent *provider.Sent, cap int) (*provider.Response, error) {
	body, ok := asSent(sent.Body)
	if !ok {
		return nil, transport.ErrUnbounded
	}
	model := sentModel(sent, body, c.route)
	known := transport.Know(ctx, c.r.models, c.r.config, c.route, model)
	if !capHeld(known.Facts, fieldOutputCap) {
		return nil, transport.ErrUnbounded
	}
	body[fieldOutputCap] = cap
	body["stream"] = false
	delete(body, "stream_options")
	if remedy, ok := known.Facts.Remedy(fieldOutputCap); ok {
		remedy.Apply(body)
	}
	response, err := c.resend(ctx, sent, body, model, known)
	if err != nil {
		known.Taught(err, body, allTurns, customTools)
		return nil, err
	}
	known.Answered(response.Usage)
	return response, nil
}

// resend sends the capped request once using the original headers, current credentials, and cache-bypass headers.
func (c *client) resend(ctx context.Context, sent *provider.Sent, body map[string]any, model string, known *transport.Model) (*provider.Response,
	error) {
	p := c.shape(ctx, &provider.Request{Model: model, Config: c.r.config, DataUse: sent.DataUse}, known)
	p.body = body
	p.refused = transport.Refused{Route: c.route, Model: model, Spec: p.spec, Kinds: c.r.providers, Sent: body, Known: known}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("failed to build provider request: %w", err)
	}
	payload = transport.Resent(sent.Body, payload)
	fresh, err := c.headers(p, nil)
	if err != nil {
		return nil, err
	}
	header := resentHeader(sent.Header, fresh)
	for _, kind := range []provider.Spec{p.spec, p.hosted} {
		for name, value := range kind.ResponseCacheOff {
			header.Set(name, value)
		}
	}
	header.Set("Content-Type", "application/json")
	header.Set("Accept", "application/json")
	address, err := c.sentAddress(sent.URL)
	if err != nil {
		return nil, err
	}
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	call.Header = header
	if c.route.Sign != nil {
		if err := c.route.Sign(call, payload); err != nil {
			return nil, fmt.Errorf("failed to sign request to %s: %w", c.route.Provider, err)
		}
	}
	timeouts := transport.Limits{Config: p.cfg, Settings: p.settings, Model: model, Local: c.route.Local}.Stream(ctx)
	call = transport.Pin(call, p.call, p.spec, p.hosted)
	response, err := transport.Send(c.r.pool.Client(p.settings, timeouts.Connect, false), call, payload, false)
	if err != nil {
		return nil, p.refused.Transport(ctx, transport.Timed(err, transport.PhaseConnect))
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
		return nil, p.refused.HTTP(response.StatusCode, data, response.Header)
	}
	data, err := transport.ReadReply(response.Body, response.Header)
	if err != nil {
		if stream, ok := errors.AsType[*transport.StreamError](err); ok {
			return nil, p.refused.Stream(stream)
		}
		return nil, p.refused.Transport(ctx, transport.Timed(err, transport.PhaseRead))
	}
	reply, whole, err := c.answer(p, response, data)
	if err != nil && capEnded(whole) {
		// A response truncated by the token cap before emitting text still consumed the prompt, which satisfies a bounded replay.
		reply = &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, FinishReason: "length"},
			FinishReason: "length", Header: response.Header, Exhausted: true}
		identified(p, reply, whole, response.Header)
		return reply, nil
	}
	if err != nil {
		return nil, c.classify(ctx, p, err)
	}
	return reply, nil
}

// capEnded reports whether a non-streaming response stopped due to the output token cap without failing or returning an error.
func capEnded(whole map[string]any) bool {
	if _, used := whole["usage"].(map[string]any); !used {
		return false
	}
	return softFailure(whole, lower(whole["status"])) == nil && !truthy(whole["error"])
}

// sentAddress returns the target URL for a replay: the route's unmasked /responses URL if it matches the recorded base URL, or went otherwise.
func (c *client) sentAddress(went string) (string, error) {
	own, err := transport.Endpoint(c.route.BaseURL, "/responses")
	if err != nil {
		return "", err
	}
	if went == "" || bareAddress(went) == bareAddress(own) {
		return own, nil
	}
	return went, nil
}

// bareAddress returns address without userinfo or query parameters.
func bareAddress(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return address
	}
	parsed.User, parsed.RawQuery, parsed.ForceQuery = nil, "", false
	return parsed.String()
}

// asSent decodes a recorded JSON object body while preserving numeric literals.
func asSent(data []byte) (map[string]any, bool) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var body map[string]any
	if decoder.Decode(&body) != nil || body == nil {
		return nil, false
	}
	return body, true
}

// sentModel returns the model from the recorded request body, or falls back to the recorded or current route model.
func sentModel(sent *provider.Sent, body map[string]any, route provider.Route) string {
	model, _ := body["model"].(string)
	return cmp.Or(strings.TrimSpace(model), sent.Route.Model, route.Model)
}

// capHeld reports whether the model accepts the output cap field directly or via a rename remedy.
func capHeld(facts provider.Facts, field string) bool {
	remedy, refused := facts.Remedy(field)
	return !refused || remedy.Kind == provider.RemedyRename
}

// resentHeader merges recorded headers with fresh credentials and redacted secret headers.
func resentHeader(carried, fresh http.Header) http.Header {
	header := carried.Clone()
	if header == nil {
		header = http.Header{}
	}
	for name, values := range fresh {
		if transport.Withheld(name) {
			header[name] = slices.Clone(values)
		}
	}
	return header
}
