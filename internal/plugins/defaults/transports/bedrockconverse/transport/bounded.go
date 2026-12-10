package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/credentials/aws"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// Field a Converse request caps its output in
const fieldMaxTokens = "inferenceConfig.maxTokens"

// Fields of the model's own a Converse request may carry that would lift its output past the cap of its inference settings, which a replay
// leaves out
var modelCaps = []string{"max_tokens", "max_completion_tokens", "max_output_tokens", "maxTokens"}

// Bounds reports whether the attempt can go again with its output held to the cap: an attempt of this wire's API that asks no reasoning
// budget, which the model needs room above the cap for and keys its cache on
func (c *client) Bounds(sent *provider.Sent, cap int) bool {
	if sent == nil || sent.Mode != c.route.Mode || sent.Attempt.Budget || cap < 1 {
		return false
	}
	_, ok := decoded(sent.Body)
	return ok
}

// Replay sends the attempt again as it went, to the Converse operation that answers whole, with its output held to the cap, and reads the
// answer as a reply that came whole is read. A refusal teaches what it says of the model and is returned as it is, never sent again.
// ErrUnbounded for a model whose provider refused the cap field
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

// resend sends the bounded body once to where the attempt went, with the headers it carried, signed or keyed as the route is now and with
// the headers that keep it out of the kind's response cache, and reads the answer
func (c *client) resend(ctx context.Context, sent *provider.Sent, body map[string]any, model string, known *transport.Model) (*provider.Response,
	error) {
	p := c.shape(ctx, &provider.Request{Model: model, Config: c.r.config, DataUse: sent.DataUse}, known)
	p.body = body
	p.refused = transport.Refused{Route: c.route, Model: model, Spec: p.spec, Sent: body, Known: known}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("The request to Bedrock could not be built: %w", err)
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

// sentAddress returns where the attempt goes again: the address it went to, at the operation that answers whole for one that streamed,
// else the model's Converse operation at the route's address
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
// such as a header whose name says it holds a secret, as the wire gives them now. Signing or the key adds the credential after them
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
