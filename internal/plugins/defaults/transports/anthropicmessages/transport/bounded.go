package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// framing lists transport headers managed by the HTTP client that must not be restored on replay.
var framing = []string{"Content-Length", "Content-Encoding", "Transfer-Encoding", "Host", "Connection"}

// Bounds reports whether a recorded attempt can be replayed with max_tokens capped (requires a JSON object body with no reasoning budget).
func (c *client) Bounds(sent *provider.Sent, cap int) bool {
	if sent == nil || sent.Mode != c.route.Mode || sent.Attempt.Budget || cap < 1 {
		return false
	}
	_, err := sentBody(sent)
	return err == nil
}

// Replay resends a recorded attempt once as a non-streaming request with max_tokens set to cap, preserving its original URL and headers with fresh auth.
func (c *client) Replay(ctx context.Context, sent *provider.Sent, cap int) (*provider.Response, error) {
	body, err := sentBody(sent)
	if err != nil {
		return nil, err
	}
	body["max_tokens"] = cap
	delete(body, "stream")
	cfg := c.r.config
	model := cmp.Or(strings.TrimSpace(transport.Text(body["model"])), sent.Route.Model, c.route.Model)
	known := transport.Know(ctx, c.r.models, cfg, c.route, model)
	spec := c.kind(cfg)
	owner, claims := c.claim(spec)
	hosted := hostedBy(spec, owner, claims)
	settings := cfg.View(providerconfig.Key).View(c.route.Provider)
	p := &prepared{route: c.route, spec: spec, hosted: hosted, where: platform(c.route, spec, hosted), model: model, body: body,
		settings: settings, known: map[string]bool{}, knowledge: known}
	p.subscription = claims && subscription(c.route, p.where, owner)
	p.call = &provider.Call{Context: ctx, Route: c.route, Model: model, Settings: settings, Config: cfg, Kind: c.r.providers.Spec,
		Facts: known.Facts, Fresh: true, DataUse: sent.DataUse}
	p.refused = transport.Refused{Route: c.route, Model: model, Spec: spec, Kinds: c.r.providers, Sent: body, Known: known}
	address, payload, err := p.replayed(sent)
	if err != nil {
		return nil, err
	}
	payload = transport.Resent(sent.Body, payload)
	if p.header, err = c.replayHeader(p, sent, cfg); err != nil {
		return nil, err
	}
	timeouts := transport.Limits{Config: cfg, Settings: settings, Model: model, Local: c.route.Local, Tokens: known.Tokens(body)}.Stream(ctx)
	message, response, err := c.whole(ctx, p, address, payload, timeouts, nil)
	if err != nil {
		known.Taught(err, body)
		return nil, err
	}
	reply := c.replied(p, message, response.Header, response.StatusCode)
	known.Answered(reply.Usage)
	shortened(known, body, reply.Usage)
	return reply, nil
}

// sentBody decodes the recorded request body into a JSON map while preserving number precision, returning transport.ErrUnbounded otherwise.
func sentBody(sent *provider.Sent) (map[string]any, error) {
	var body map[string]any
	if sent == nil || !transport.Exact(sent.Body, &body) || body == nil {
		return nil, transport.ErrUnbounded
	}
	return body, nil
}

// replayed returns the target URL and marshaled body for a replay, converting streaming Bedrock/Vertex endpoints to non-streaming equivalents.
func (p *prepared) replayed(sent *provider.Sent) (string, []byte, error) {
	switch p.where {
	case onBedrock, onVertex:
		payload, err := json.Marshal(p.body)
		return wholeAddress(sent.URL), payload, err
	}
	return p.target(false)
}

// wholeAddress rewrites streaming Bedrock or Vertex endpoint paths to their non-streaming counterparts.
func wholeAddress(address string) string {
	if rest, ok := strings.CutSuffix(address, "/invoke-with-response-stream"); ok {
		return rest + "/invoke"
	}
	if rest, ok := strings.CutSuffix(address, ":streamRawPredict"); ok {
		return rest + ":rawPredict"
	}
	return address
}

// replayHeader builds the headers for a replay by restoring withheld auth and provider headers onto the recorded request headers.
func (c *client) replayHeader(p *prepared, sent *provider.Sent, cfg *config.Config) (http.Header, error) {
	given := http.Header{}
	if p.hosted.Name != p.spec.Name {
		for name, value := range p.hosted.Headers {
			given.Set(name, value)
		}
	}
	for name, value := range c.route.Headers {
		given.Set(name, value)
	}
	if err := transport.Extra(given, cfg, p.spec, c.route, p.settings, "", false); err != nil {
		return nil, err
	}
	form := c.route.KeyForm()
	if p.subscription {
		form = provider.KeyBearer
	}
	if c.route.Sign == nil {
		form.Set(given, c.route.APIKey)
	}
	h := restored(sent.Header, given)
	h.Set("Accept", "application/json")
	return h, nil
}

// restored copies recorded headers and restores withheld headers from given, excluding framing headers.
func restored(recorded, given http.Header) http.Header {
	h := recorded.Clone()
	if h == nil {
		h = http.Header{}
	}
	for name, values := range given {
		if transport.Withheld(name) && !slices.ContainsFunc(framing, func(f string) bool { return strings.EqualFold(f, name) }) {
			h[name] = slices.Clone(values)
		}
	}
	return h
}
