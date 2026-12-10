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
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// Field a generateContent request caps its output in
const fieldMaxOutput = "generationConfig.maxOutputTokens"

// Bounds reports whether the attempt can go again with its output held to the cap: an attempt of this wire's API whose request does not
// ask the model to think, which the API lets past the cap
func (c *client) Bounds(sent *provider.Sent, cap int) bool {
	if sent == nil || sent.Mode != c.route.Mode || cap < 1 {
		return false
	}
	body, ok := asSent(sent.Body)
	if !ok {
		return false
	}
	request, ok := c.generate(body)
	return ok && !thinks(request)
}

// Replay sends the attempt again as it went, to the method of the API that answers whole and with its output held to the cap, and reads the
// answer as one event of a stream is read. A refusal teaches what it says of the model and is returned as it is, never sent again.
// ErrUnbounded for a model whose provider refused the cap field
func (c *client) Replay(ctx context.Context, sent *provider.Sent, cap int) (*provider.Response, error) {
	body, ok := asSent(sent.Body)
	if !ok {
		return nil, transport.ErrUnbounded
	}
	request, ok := c.generate(body)
	if !ok || thinks(request) {
		return nil, transport.ErrUnbounded
	}
	asked := &provider.Request{Model: sentModel(sent, body, c.route), DataUse: sent.DataUse}
	known := c.r.builder.Know(ctx, c.route, asked)
	if !capHeld(known.Facts, fieldMaxOutput) {
		return nil, transport.ErrUnbounded
	}
	generation, _ := request["generationConfig"].(map[string]any)
	if generation == nil {
		generation = map[string]any{}
		request["generationConfig"] = generation
	}
	generation["maxOutputTokens"] = cap
	if remedy, ok := known.Facts.Remedy(fieldMaxOutput); ok {
		remedy.Apply(request)
	}
	response, err := c.resend(ctx, sent, body, request, asked, known)
	if err != nil {
		known.Taught(err, request, c.readers()...)
		return nil, err
	}
	known.Answered(response.Usage)
	return response, nil
}

// resend sends the bounded body once to where the attempt went, with the headers it carried, the credential the route holds now and the
// headers that keep it out of the kind's response cache, and reads the answer
func (c *client) resend(ctx context.Context, sent *provider.Sent, body, request map[string]any, asked *provider.Request,
	known *transport.Model) (*provider.Response, error) {
	built, err := c.r.builder.Build(ctx, c.route, asked, known)
	if err != nil {
		return nil, err
	}
	p := &prepared{built: built, model: asked.Model, request: request}
	refused := built.Refused()
	refused.Sent = request
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("The request to Gemini could not be built: %w", err)
	}
	payload = transport.Resent(sent.Body, payload)
	fresh, err := c.header(ctx, asked, built)
	if err != nil {
		return nil, err
	}
	header := resentHeader(sent.Header, fresh)
	spec, hosted := built.Kinds()
	for _, kind := range []provider.Spec{spec, hosted} {
		for name, value := range kind.ResponseCacheOff {
			header.Set(name, value)
		}
	}
	header.Set("Content-Type", "application/json")
	if c.plain() {
		header.Del("Accept")
	} else {
		header.Set("Accept", "application/json")
	}
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, c.sentAddress(sent.URL, p.model), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	call.Header = header
	timeouts := built.Limits().Stream(ctx)
	call = transport.Pin(call, built.Call(), spec, hosted)
	response, err := transport.Send(c.sender(built.Settings(), timeouts.Connect), call, payload, false)
	if err != nil {
		return nil, refused.Transport(ctx, transport.Timed(err, transport.PhaseConnect))
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
		return nil, c.refusalOf(refused, p.service(), response.StatusCode, response.Header, data)
	}
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, refused.Transport(ctx, transport.Timed(err, transport.PhaseRead))
	}
	var event map[string]any
	if json.Unmarshal(data, &event) != nil || event == nil {
		return nil, refused.Stream(transport.FrameError(string(data), response.Header))
	}
	if c.assist != nil {
		event = unwrapped(event)
	}
	return c.answered(p, refused, event, response)
}

// answered returns the reply of a whole generateContent answer, read as the one event of a stream: the safety filter's block of the prompt,
// or the reply with the answer's id, who served it, the model that served it and the tier it went at. An answer the cap ended before it
// named an end ends there with the usage it reports
func (c *client) answered(p *prepared, refused transport.Refused, event map[string]any, response *http.Response) (*provider.Response, error) {
	pieces, err := translate(event, p.model, newSlots())
	if err != nil {
		if stream, ok := errors.AsType[*transport.StreamError](err); ok {
			stream.Header = response.Header
			return nil, refused.Stream(stream)
		}
		return nil, err
	}
	if transport.Text(candidate(event)["finishReason"]) == "" {
		last := chunk(cmp.Or(transport.Text(event["modelVersion"]), p.model), nil, "length")
		if meta, ok := event["usageMetadata"].(map[string]any); ok && len(meta) > 0 {
			last["usage"] = usage(meta)
		}
		pieces = append(pieces, last)
	}
	chunks := p.built.Chunks(nil, response.Header, response.StatusCode)
	for _, piece := range pieces {
		stop, err := chunks.Feed(piece)
		if err != nil {
			return nil, err
		}
		if stop {
			break
		}
	}
	reply, err := chunks.Finish()
	if err != nil {
		return nil, err
	}
	reply.ID = strings.TrimSpace(transport.Text(event["responseId"]))
	reply.Upstream = transport.Upstream(event)
	reply.Model = transport.Served(response.Header, response.StatusCode, reply.Model, refused.Spec.ServedHeaders)
	if reply.Usage != nil {
		tier, _ := p.request["service_tier"].(string)
		reply.Usage.Tier = servedTier(tier, response.Header)
	}
	return reply, nil
}

// generate returns the generateContent request of a recorded body: the body itself, or the request a Code Assist envelope holds. false for
// an envelope that holds none
func (c *client) generate(body map[string]any) (map[string]any, bool) {
	if c.assist == nil {
		return body, true
	}
	request, ok := body["request"].(map[string]any)
	return request, ok
}

// thinks reports whether the generateContent request asks the model to think: a thinking config that names a level, or any budget but 0,
// which leaves thinking at the model's own default when it names none
func thinks(request map[string]any) bool {
	generation, _ := request["generationConfig"].(map[string]any)
	config, ok := generation["thinkingConfig"].(map[string]any)
	if !ok {
		return false
	}
	level := strings.TrimSpace(transport.Text(config["thinkingLevel"]))
	return level != "" || fmt.Sprint(config["thinkingBudget"]) != "0"
}

// sentAddress returns where the attempt goes again: the address it went to, at the method that answers whole for one that streamed, else
// that method of the model at the route's address
func (c *client) sentAddress(went, model string) string {
	address, _, _ := strings.Cut(went, "?")
	if streamed, ok := strings.CutSuffix(address, ":streamGenerateContent"); ok {
		return streamed + ":generateContent"
	}
	if strings.HasSuffix(address, ":generateContent") {
		return address
	}
	if c.assist != nil {
		return c.base + ":generateContent"
	}
	return c.base + "/models/" + model + ":generateContent"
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

// sentModel returns the model a recorded attempt asked, as transport.Registry.Replay reads it: the body's model, which a Code Assist
// envelope names, else the model of the route it went on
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
