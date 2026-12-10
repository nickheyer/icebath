package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// Headers the HTTP client or the encoding of a body sets on a request, which a replay never restores from the route
var framing = []string{"Content-Length", "Content-Encoding", "Transfer-Encoding", "Host", "Connection"}

// Bounds reports whether a recorded attempt of this API can go again with its output held to the cap: a body that is a JSON object and asks
// no reasoning budget, which the output cap must stay above and which the provider keys its cache on
func (c *client) Bounds(sent *provider.Sent, cap int) bool {
	if sent == nil || sent.Mode != c.route.Mode || sent.Attempt.Budget || cap < 1 {
		return false
	}
	_, err := sentBody(sent)
	return err == nil
}

// Replay sends a recorded attempt again, once, with the body it went with made a bounded replay by transport.BoundedChat: answered whole,
// its output held to the cap in the field the body or the route's kind caps it in, under the name a refusal of the field taught, and no
// field left that could lift the cap. It goes to the route's chat completions address with the headers the attempt carried, keyed or signed
// the way the route sends now and kept out of every response cache of the route's kinds, every value of the body it left as it was sent
// with its recorded bytes. The answer is read as the wire reads a whole answer, its usage counted whatever it holds. A refusal teaches the
// model's facts what it says, such as the least output cap the model takes, and comes back as it is. ErrUnbounded for a reasoning effort
// asked of a model whose reasoning is a token budget, which a server turns the effort into, keys its cache on and keeps above the output
// cap, and for a model that takes none of the fields the cap goes in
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
	p := c.shape(ctx, &provider.Request{Model: model, Config: cfg, Fresh: true, DataUse: sent.DataUse}, known)
	transport.BoundedChat(body, cap, cmp.Or(p.spec.CapField, p.hosted.CapField))
	if !capHeld(body, known.Facts) {
		return nil, transport.ErrUnbounded
	}
	p.body, p.tokens = body, known.Tokens(body)
	if p.url, err = transport.Endpoint(c.route.BaseURL, "/chat/completions"); err != nil {
		return nil, err
	}
	if p.header, err = c.replayHeader(p, sent); err != nil {
		return nil, err
	}
	p.limits = transport.Limits{Config: cfg, Settings: p.settings, Model: model, Local: p.local, Tokens: p.tokens}
	p.refused = transport.Refused{Route: c.route, Model: model, Spec: p.spec, Sent: body, Known: known}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("The request to the provider could not be built: %w", err)
	}
	payload = transport.Resent(sent.Body, payload)
	timeouts := p.limits.Stream(ctx)
	if known.Facts.AskedTier(body) == "flex" {
		timeouts = timeouts.Flex()
	}
	completion, response, err := c.whole(ctx, p, payload, timeouts, nil)
	if err != nil {
		known.Taught(err, body)
		return nil, err
	}
	reply, err := c.replied(p, completion, response.Header, response.StatusCode)
	if err != nil {
		return nil, err
	}
	known.Answered(reply.Usage)
	shortened(known, body, reply.Usage)
	return reply, nil
}

// sentBody returns the body of a recorded attempt as a JSON object of its own, each number kept as written. ErrUnbounded for a body that is
// no JSON object, such as one whose encoding the record could not undo, which no cap can be set in
func sentBody(sent *provider.Sent) (map[string]any, error) {
	var body map[string]any
	if sent == nil || !transport.Exact(sent.Body, &body) || body == nil {
		return nil, transport.ErrUnbounded
	}
	return body, nil
}

// capHeld makes in the bounded body what the model's refusals taught of the fields that hold its cap, and reports whether a field still holds
// it: one nothing refused, or one a refusal taught to send under another name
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

// replayHeader returns the headers a replay of the recorded attempt goes with: those the attempt carried, with every header the record
// withheld for holding a credential restored as the route sends it now, from the route's own headers, the headers the provider adds and the
// route's key in its form, then the headers that keep the replay out of a response cache over all of them. A route that signs its requests
// is signed as the replay goes out
func (c *client) replayHeader(p *prepared, sent *provider.Sent) (http.Header, error) {
	given := http.Header{}
	for name, value := range c.route.Headers {
		given.Set(name, value)
	}
	if err := transport.Extra(given, p.call.Config, p.spec, c.route, p.settings, "", true); err != nil {
		return nil, err
	}
	if c.route.Sign == nil {
		c.route.KeyForm().Set(given, c.route.APIKey)
	}
	h := restored(sent.Header, given)
	uncached(h, p)
	return h, nil
}

// restored returns a copy of the recorded headers with each header the record withheld taken from the headers given, but those the HTTP
// client and the body's encoding set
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
