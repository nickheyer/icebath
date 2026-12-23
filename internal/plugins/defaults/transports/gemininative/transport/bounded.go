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

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/transport/chat"
)

// fieldMaxOutput is the generateContent path that caps output tokens.
const fieldMaxOutput = "generationConfig.maxOutputTokens"

// Bounds reports whether the recorded request can be retried with maxOutputTokens set (excluded when thinking is active).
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

// Replay resends the recorded request to the non-streaming generateContent endpoint with maxOutputTokens set to cap. Returns ErrUnbounded if thinking is active or the field was refused.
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

// resend sends the capped request once using recorded headers, fresh credentials, and cache-bypass headers.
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
		return nil, fmt.Errorf("failed to build Gemini request: %w", err)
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
	data, err := transport.ReadReply(response.Body, response.Header)
	if err != nil {
		if stream, ok := errors.AsType[*transport.StreamError](err); ok {
			return nil, refused.Stream(stream)
		}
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

// answered converts a non-streaming generateContent response into a provider.Response.
func (c *client) answered(p *prepared, refused transport.Refused, event map[string]any, response *http.Response) (*provider.Response, error) {
	if errObj, ok := event["error"].(map[string]any); ok && len(errObj) > 0 {
		status := transport.PayloadStatus(event)
		if status >= 400 || c.assist != nil {
			raw, _ := json.Marshal(event)
			return nil, c.refusalOf(refused, p.service(), status, response.Header, raw)
		}
	}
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
		pieces = append(pieces, chat.Chunk{Body: last})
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

// generate extracts the inner generateContent request from body.
func (c *client) generate(body map[string]any) (map[string]any, bool) {
	if c.assist == nil {
		return body, true
	}
	request, ok := body["request"].(map[string]any)
	return request, ok
}

// thinks reports whether the generateContent request enables thinking.
func thinks(request map[string]any) bool {
	generation, _ := request["generationConfig"].(map[string]any)
	config, ok := generation["thinkingConfig"].(map[string]any)
	if !ok {
		return false
	}
	level := strings.TrimSpace(transport.Text(config["thinkingLevel"]))
	return level != "" || fmt.Sprint(config["thinkingBudget"]) != "0"
}

// sentAddress returns the non-streaming generateContent URL for a replay.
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

// sentModel returns the model from the recorded request body or falls back to the route model.
func sentModel(sent *provider.Sent, body map[string]any, route provider.Route) string {
	model, _ := body["model"].(string)
	return cmp.Or(strings.TrimSpace(model), sent.Route.Model, route.Model)
}

// capHeld reports whether the model accepts maxOutputTokens directly or via a rename remedy.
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
