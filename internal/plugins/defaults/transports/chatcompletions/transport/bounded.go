package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/transport/chat"
)

// framing lists transport-managed HTTP headers that replay never restores from route headers.
var framing = []string{"Content-Length", "Content-Encoding", "Transfer-Encoding", "Host", "Connection"}

// Bounds reports whether a recorded request can be replayed with an output cap.
// Requests with a reasoning budget or non-object bodies are excluded.
func (c *client) Bounds(sent *provider.Sent, cap int) bool {
	if sent == nil || sent.Mode != c.route.Mode || sent.Attempt.Budget || cap < 1 {
		return false
	}
	_, err := sentBody(sent)
	return err == nil
}

// Replay re-sends a recorded request once with output capped by transport.BoundedChat, using current route credentials and cache-bypass headers.
// It returns ErrUnbounded if the model requires a reasoning budget or refuses all cap fields.
func (c *client) Replay(ctx context.Context, sent *provider.Sent, cap int) (*provider.Response, error) {
	body, err := sentBody(sent)
	if err != nil {
		return nil, err
	}
	cfg := c.r.config
	model := cmp.Or(strings.TrimSpace(transport.Text(body["model"])), sent.Route.Model, c.route.Model)
	known := transport.Know(ctx, c.r.models, cfg, c.route, model)
	if sent.Attempt.Effort && known.Facts.Reasoning.Budget {
		return nil, transport.ErrUnbounded
	}
	p := c.r.builder.Shape(ctx, c.route, &provider.Request{Model: model, Config: cfg, Fresh: true, DataUse: sent.DataUse}, known)
	spec, hosted := p.Kinds()
	transport.BoundedChat(body, cap, cmp.Or(spec.CapField, hosted.CapField))
	if !capHeld(body, known.Facts) {
		return nil, transport.ErrUnbounded
	}
	p.SetBody(body, known.Tokens(body))
	address, err := transport.Endpoint(c.route.BaseURL, "/chat/completions")
	if err != nil {
		return nil, err
	}
	p.SetURL(address)
	header, err := c.replayHeader(p, sent)
	if err != nil {
		return nil, err
	}
	p.SetHeader(header)
	p.SetLimits(transport.Limits{Config: cfg, Settings: p.Settings(), Model: model, Local: p.Local(), Tokens: p.Tokens()})
	p.SetRefused(transport.Refused{Route: c.route, Model: model, Spec: spec, Kinds: c.r.providers, Sent: body, Known: known})
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("failed to build provider request: %w", err)
	}
	payload = transport.Resent(sent.Body, payload)
	timeouts := p.Limits().Stream(ctx)
	if known.Facts.AskedTier(body) == "flex" {
		timeouts = timeouts.Flex()
	}
	completion, response, err := c.whole(ctx, p, payload, timeouts, nil)
	if err != nil {
		known.Taught(err, body)
		return nil, err
	}
	reply, err := p.Replied(completion, response.Header, response.StatusCode)
	if err != nil {
		return nil, err
	}
	known.Answered(reply.Usage)
	chat.Shortened(known, body, reply.Usage)
	return reply, nil
}

// sentBody returns the recorded request body as a JSON object while preserving numeric formatting, or ErrUnbounded if it is not a JSON object.
func sentBody(sent *provider.Sent) (map[string]any, error) {
	var body map[string]any
	if sent == nil || !transport.Exact(sent.Body, &body) || body == nil {
		return nil, transport.ErrUnbounded
	}
	return body, nil
}

// capHeld applies learned cap-field remedies to body and reports whether an accepted output cap field remains active.
func capHeld(body map[string]any, facts provider.Facts) bool {
	held := false
	for _, field := range []string{"max_completion_tokens", "max_tokens"} {
		if _, ok := body[field]; !ok {
			continue
		}
		remedy, refused := facts.Remedy(field)
		if !refused {
			held = true
			continue
		}
		if remedy.Apply(body) && remedy.Kind == provider.RemedyRename {
			held = true
		}
	}
	return held
}

// replayHeader builds the headers for a replay by restoring redacted credential headers from the current route and applying cache-bypass headers.
func (c *client) replayHeader(p *chat.Built, sent *provider.Sent) (http.Header, error) {
	spec, _ := p.Kinds()
	given := http.Header{}
	for name, value := range c.route.Headers {
		given.Set(name, value)
	}
	if err := transport.Extra(given, p.Call().Config, spec, c.route, p.Settings(), "", true); err != nil {
		return nil, err
	}
	if c.route.Sign == nil {
		c.route.KeyForm().Set(given, c.route.APIKey)
	}
	h := restored(sent.Header, given)
	p.Uncached(h)
	return h, nil
}

// restored copies recorded headers and replaces withheld credential headers from given, excluding transport-managed framing headers.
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
