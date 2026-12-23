package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/credentials/aws"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// fieldMaxTokens is the Converse request path for max output tokens.
const fieldMaxTokens = "inferenceConfig.maxTokens"

// modelCaps lists model-specific cap fields removed from additionalModelRequestFields on bounded replay.
var modelCaps = []string{"max_tokens", "max_completion_tokens", "max_output_tokens", "maxTokens"}

// Bounds reports whether a recorded Converse request can be replayed with maxTokens capped (requires no reasoning budget).
func (c *client) Bounds(sent *provider.Sent, cap int) bool {
	if sent == nil || sent.Mode != c.route.Mode || sent.Attempt.Budget || cap < 1 {
		return false
	}
	_, ok := decoded(sent.Body)
	return ok
}

// Replay resends a recorded Converse attempt as a non-streaming request with maxTokens set to cap, returning transport.ErrUnbounded if capped output is unsupported.
func (c *client) Replay(ctx context.Context, sent *provider.Sent, cap int) (*provider.Response, error) {
	body, ok := decoded(sent.Body)
	if !ok {
		return nil, transport.ErrUnbounded
	}
	model := sentModel(sent, body, c.route)
	known := transport.Know(ctx, c.r.models, c.r.config, c.route, model)
	if !capHeld(known.Facts, fieldMaxTokens) {
		return nil, transport.ErrUnbounded
	}
	inference, _ := body["inferenceConfig"].(map[string]any)
	if inference == nil {
		inference = map[string]any{}
	}
	inference["maxTokens"] = cap
	body["inferenceConfig"] = inference
	if fields, ok := body["additionalModelRequestFields"].(map[string]any); ok {
		for _, key := range modelCaps {
			delete(fields, key)
		}
	}
	if remedy, ok := known.Facts.Remedy(fieldMaxTokens); ok {
		remedy.Apply(body)
	}
	response, err := c.resend(ctx, sent, body, model, known)
	if err != nil {
		known.Taught(err, body, readConverse)
		return nil, err
	}
	known.Answered(response.Usage)
	return response, nil
}

// resend dispatches the bounded Converse request using recorded headers with fresh auth and cache-bypass headers.
func (c *client) resend(ctx context.Context, sent *provider.Sent, body map[string]any, model string, known *transport.Model) (*provider.Response,
	error) {
	p := c.shape(ctx, &provider.Request{Model: model, Config: c.r.config, DataUse: sent.DataUse}, known)
	p.body = body
	p.refused = transport.Refused{Route: c.route, Model: model, Spec: p.spec, Kinds: c.r.providers, Sent: body, Known: known}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("Failed to marshal Bedrock request: %w", err)
	}
	payload = transport.Resent(sent.Body, payload)
	fresh, err := c.header(p)
	if err != nil {
		return nil, err
	}
	header := resentHeader(sent.Header, fresh)
	for name, value := range p.spec.ResponseCacheOff {
		header.Set(name, value)
	}
	header.Set("Content-Type", "application/json")
	call, payload, err := c.signed(ctx, c.sentAddress(sent.URL, model), header, payload)
	if err != nil {
		return nil, err
	}
	timeouts := transport.Limits{Config: p.call.Config, Settings: p.settings, Model: model, Local: c.route.Local}.Stream(ctx)
	call = transport.Pin(call, p.call, p.spec)
	response, err := transport.Send(c.r.pool.Client(p.settings, timeouts.Connect, false), call, payload, false)
	if err != nil {
		return nil, p.refused.Transport(ctx, transport.Timed(err, transport.PhaseConnect))
	}
	defer response.Body.Close()
	return c.whole(ctx, p, response)
}

// sentAddress returns the non-streaming /converse URL corresponding to the recorded request.
func (c *client) sentAddress(went, model string) string {
	address, _, _ := strings.Cut(went, "?")
	if streamed, ok := strings.CutSuffix(address, "/converse-stream"); ok {
		return streamed + "/converse"
	}
	if strings.HasSuffix(address, "/converse") {
		return address
	}
	return strings.TrimRight(c.route.BaseURL, "/") + aws.ModelPath(model, "converse")
}

// sentModel extracts the model ID from the recorded body, route, or client route.
func sentModel(sent *provider.Sent, body map[string]any, route provider.Route) string {
	model, _ := body["model"].(string)
	return cmp.Or(strings.TrimSpace(model), sent.Route.Model, route.Model)
}

// capHeld reports whether model facts allow setting maxTokens (or renaming it).
func capHeld(facts provider.Facts, field string) bool {
	remedy, refused := facts.Remedy(field)
	return !refused || remedy.Kind == provider.RemedyRename
}

// resentHeader restores withheld auth headers onto recorded headers.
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
