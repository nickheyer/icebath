package transport

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Field a Responses request caps its output in
const fieldOutputCap = "max_output_tokens"

// Bounds reports whether the attempt can go again with its output held to the cap: an attempt of this wire's API at an address other than
// ChatGPT's Codex backend, which refuses an output cap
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

// Replay sends the attempt again as it went, not streamed and with its output held to the cap, and reads the answer as a reply that came
// whole is read. A refusal teaches what it says of the model and is returned as it is, never sent again. ErrUnbounded for a model whose
// provider refused the cap field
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
		known.Taught(err, body, allTurns)
		return nil, err
	}
	known.Answered(response.Usage)
	return response, nil
}

// resend sends the bounded body once to where the attempt went, with the headers it carried, the credential the route holds now and the
// headers that keep it out of the kind's response cache, and reads the answer
func (c *client) resend(ctx context.Context, sent *provider.Sent, body map[string]any, model string, known *transport.Model) (*provider.Response,
	error) {
	p := c.shape(ctx, &provider.Request{Model: model, Config: c.r.config, DataUse: sent.DataUse}, known)
	p.body = body
	p.refused = transport.Refused{Route: c.route, Model: model, Spec: p.spec, Sent: body, Known: known}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("The request to the provider could not be built: %w", err)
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
			return nil, fmt.Errorf("The request to %s could not be signed: %w", c.route.Provider, err)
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
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, p.refused.Transport(ctx, transport.Timed(err, transport.PhaseRead))
	}
	reply, whole, err := c.answer(p, response, data)
	if err != nil && capEnded(whole) {
		// A reply the cap ended before it wrote anything still read the prompt, which is all a replay asks of it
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

// capEnded reports whether a Responses object the provider sent whole is one the output cap ended: it counts the tokens it used, and it
// neither failed nor carries an error
func capEnded(whole map[string]any) bool {
	if _, used := whole["usage"].(map[string]any); !used {
		return false
	}
	return softFailure(whole, lower(whole["status"])) == nil && !truthy(whole["error"])
}

// sentAddress returns where the attempt went: the wire's own address of the route when the attempt went there, which keeps any value of
// its query the record masked, else the address it went to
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

// bareAddress returns the address without its credential and its query
func bareAddress(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return address
	}
	parsed.User, parsed.RawQuery, parsed.ForceQuery = nil, "", false
	return parsed.String()
}

// asSent decodes the body of a recorded attempt with each number kept as written, so it goes again as it went. false for a body that is
// no JSON object
func asSent(data []byte) (map[string]any, bool) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var body map[string]any
	if decoder.Decode(&body) != nil || body == nil {
		return nil, false
	}
	return body, true
}

// sentModel returns the model a recorded attempt asked, as transport.Registry.Replay reads it: the body's model, else the model of the
// route it went on
func sentModel(sent *provider.Sent, body map[string]any, route provider.Route) string {
	model, _ := body["model"].(string)
	return cmp.Or(strings.TrimSpace(model), sent.Route.Model, route.Model)
}

// capHeld reports whether the facts let a request carry its output cap in the field: no refusal of the field, or one that sends its value
// under another field
func capHeld(facts provider.Facts, field string) bool {
	remedy, refused := facts.Remedy(field)
	return !refused || remedy.Kind == provider.RemedyRename
}

// resentHeader returns the headers an attempt goes again with: those it carried as the record keeps them, and those the record withholds,
// such as its credential and a header whose name says it holds a secret, as the wire gives them now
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
