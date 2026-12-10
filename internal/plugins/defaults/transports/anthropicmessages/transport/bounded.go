package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// Headers the HTTP client or the encoding of a body sets on a request, which a replay never restores from the route
var framing = []string{"Content-Length", "Content-Encoding", "Transfer-Encoding", "Host", "Connection"}

// Bounds reports whether a recorded attempt of this API can go again with its output held to the cap: a body that is a JSON object and asks
// no reasoning budget, which the output cap must stay above and which the API keys its cache on
func (c *client) Bounds(sent *provider.Sent, cap int) bool {
	if sent == nil || sent.Mode != c.route.Mode || sent.Attempt.Budget || cap < 1 {
		return false
	}
	_, err := sentBody(sent)
	return err == nil
}

// Replay sends a recorded attempt again, once, with the body it went with, its output held to the cap and answered whole: max_tokens set to
// the cap and the stream left out. It goes to the address the attempt went to, with the headers it carried, keyed or signed the way the
// route sends now and kept out of every response cache of the route's kinds. The answer is read as the wire reads a whole answer, its usage
// counted also when the cap left it no content. A refusal teaches the model's facts what it says, such as the least output cap the model
// takes, and comes back as it is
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
	p.refused = transport.Refused{Route: c.route, Model: model, Spec: spec, Sent: body, Known: known}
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

// sentBody returns the body of a recorded attempt as a JSON object of its own, each number kept as written. ErrUnbounded for a body that is
// no JSON object, such as one whose encoding the record could not undo, which no cap can be set in
func sentBody(sent *provider.Sent) (map[string]any, error) {
	var body map[string]any
	if sent == nil || !transport.Exact(sent.Body, &body) || body == nil {
		return nil, transport.ErrUnbounded
	}
	return body, nil
}

// replayed returns where a replay of the recorded attempt goes, and the body it sends. On Bedrock and Vertex it is the address the attempt
// went to, asked for a whole answer, as the address there names the model the attempt was sent for. On the API's own address it is the
// address the route gives, which the record of the attempt shows with any credential in its query masked
func (p *prepared) replayed(sent *provider.Sent) (string, []byte, error) {
	switch p.where {
	case onBedrock, onVertex:
		payload, err := json.Marshal(p.body)
		return wholeAddress(sent.URL), payload, err
	}
	return p.target(false)
}

// wholeAddress returns the address a streamed attempt went to on Bedrock or Vertex as the address of the same request answered whole:
// Bedrock's invoke for its streaming invoke, Vertex's rawPredict for its streamRawPredict. Any other address is its own
func wholeAddress(address string) string {
	if rest, ok := strings.CutSuffix(address, "/invoke-with-response-stream"); ok {
		return rest + "/invoke"
	}
	if rest, ok := strings.CutSuffix(address, ":streamRawPredict"); ok {
		return rest + ":rawPredict"
	}
	return address
}

// replayHeader returns the headers a replay of the recorded attempt goes with: those the attempt carried, asking for a whole answer, with
// every header the record withheld for holding a credential restored as the route sends it now: from the headers of the kind claiming the
// route's address, the route's own headers, the headers the provider adds, and the route's key in its form, a subscription's token as a
// bearer token. A route that signs its requests is signed as the replay goes out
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
