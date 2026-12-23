package transport

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// carrier is the message carrier key for the Anthropic Messages transport.
const carrier = string(provider.ModeAnthropicMessages)

// recoveries caps retry attempts per request for beta, signature, and fast-mode fallbacks.
const recoveries = 3

// fastLimits lists rate-limit headers indicating zero fast-mode capacity.
var fastLimits = []string{"anthropic-fast-input-tokens-limit", "anthropic-fast-output-tokens-limit"}

type registrant struct {
	config    *config.Config
	providers *provider.Registry
	models    *models.Models
	registry  *transport.Registry
	pool      transport.Pool
	claude    claudeCode
	rejected  *rejections
	// Per-route capability flags cached after provider rejections.
	drop1M, buffer, unstreamed sync.Map
}

func Register(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, m *models.Models) {
	registry.Register(&registrant{config: cfg, providers: providers, models: m, registry: registry,
		rejected: &rejections{dir: filepath.Join(cfg.Dir(), "cache"), sessions: map[string]map[string]bool{}}})
}

// Rebuild resets pooled HTTP connections after a transient transport failure on a matching route.
func (r *registrant) Rebuild(route provider.Route) bool {
	return route.Mode == provider.ModeAnthropicMessages && r.pool.Reset()
}

func (r *registrant) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeAnthropicMessages: func(route provider.Route) (provider.Client, error) {
			return &client{r: r, route: route}, nil
		},
	}
}

type client struct {
	r     *registrant
	route provider.Route
}

func (c *client) Route() provider.Route {
	return c.route
}

// key identifies a route for per-session capability caching.
func (c *client) key() string {
	return c.route.Provider + "\x00" + c.route.Model + "\x00" + strings.TrimRight(c.route.BaseURL, "/")
}

func (c *client) buffered(p *prepared) bool {
	_, ok := c.r.buffer.Load(c.key())
	return ok
}

// slowError triggers a fallback from fast mode to standard speed.
type slowError struct{ failure *provider.APIError }

func (e *slowError) Error() string { return e.failure.Error() }

func (e *slowError) Unwrap() error { return e.failure }

// standard returns a copy of request with tier fields stripped at all extra_body levels.
func standard(request *provider.Request, facts provider.Facts) *provider.Request {
	copied := *request
	copied.Extra = untiered(request.Extra, facts)
	return &copied
}

// untiered returns the request fields with every field that asks for a tier taken out, at each level of extra_body
func untiered(extra map[string]any, facts provider.Facts) map[string]any {
	out := facts.WithoutTier(extra)
	if nested, ok := out["extra_body"].(map[string]any); ok {
		out["extra_body"] = untiered(nested, facts)
	}
	return out
}

// Stream sends a request with automatic retries for recoverable refusals, capability lessons, and non-streaming fallbacks.
func (c *client) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	bare, slowed := false, false
	refused := func(response *provider.Response) *provider.Response {
		if slowed && response != nil {
			response.Refused = "fast"
		}
		return response
	}
	known := transport.Know(ctx, c.r.models, cmp.Or(request.Config, c.r.config), c.route, cmp.Or(strings.TrimSpace(request.Model), c.route.Model))
	answered := func(p *prepared, response *provider.Response) *provider.Response {
		if response != nil {
			known.Answered(response.Usage)
			shortened(known, p.body, response.Usage)
		}
		return refused(response)
	}
	for attempt := 0; ; attempt++ {
		asked := request
		if slowed {
			asked = standard(request, known.Facts)
		}
		p, err := c.build(ctx, asked, known, slowed)
		if err != nil {
			return nil, err
		}
		if bare {
			c.unsign(p)
		}
		var response *provider.Response
		delivered := false
		if _, off := c.r.unstreamed.Load(c.key()); off {
			response, err = c.complete(ctx, p, fn)
		} else {
			response, delivered, err = c.stream(ctx, p, fn)
		}
		if err == nil {
			return answered(p, response), nil
		}
		if delivered || ctx.Err() != nil {
			return refused(response), err
		}
		if attempt < recoveries {
			if again, rebuild := c.recover(p, err, fn); again {
				bare = bare || rebuild
				_, slow := errors.AsType[*slowError](err)
				slowed = slowed || slow
				continue
			}
		}
		if known.Taught(err, p.body, readThinking) {
			transport.Say(fn, provider.EventStatus, "The provider rejected part of the request; retrying with an adjusted payload.")
			continue
		}
		if _, off := c.r.unstreamed.Load(c.key()); !off && streamless(err, p.where) {
			log.Info().Msgf("Anthropic Messages stream unavailable for %s/%s; switching to non-streaming for this session: %s",
				c.route.Provider, c.route.Model, err)
			c.r.unstreamed.Store(c.key(), true)
			response, err := c.complete(ctx, p, fn)
			if err != nil {
				return nil, err
			}
			return answered(p, response), nil
		}
		return nil, err
	}
}

// unsign strips all signed thinking blocks from prepared messages.
func (c *client) unsign(p *prepared) {
	messages, _ := p.body["messages"].([]any)
	converted := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		if message, ok := m.(map[string]any); ok {
			converted = append(converted, message)
		}
	}
	strip(converted, nil, true)
	p.thinking = nil
}

// recover handles 1M beta, thinking signature, and fast-mode rejections, returning (retry, stripAllThinking).
func (c *client) recover(p *prepared, err error, fn provider.StreamFunc) (bool, bool) {
	if slow, ok := errors.AsType[*slowError](err); ok {
		if p.deployed {
			transport.Say(fn, provider.EventStatus, fmt.Sprintf("⚠ Fast deployment %v rejected the request (HTTP %d); falling back to standard %s deployment.",
				p.body["model"], slow.failure.StatusCode, p.model))
			log.Warn().Err(slow.failure).Msgf("Fast mode: fast deployment for %s rejected request; falling back to standard deployment", p.model)
			return true, false
		}
		transport.Say(fn, provider.EventStatus, fmt.Sprintf("⚠ Your Anthropic organization does not have fast-mode capacity for %s; falling back to standard speed for this session.",
			p.model))
		log.Warn().Err(slow.failure).Msgf("Fast mode: %s has zero fast-mode capacity; using standard speed for this session", p.model)
		return true, false
	}
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok {
		return false, false
	}
	text := strings.ToLower(failure.Message)
	if failure.StatusCode == 400 && strings.Contains(text, "long context beta") && strings.Contains(text, "yet available") {
		if _, dropped := c.r.drop1M.LoadOrStore(c.key(), true); !dropped {
			log.Info().Msgf("Anthropic rejected the 1M context beta for %s; retrying without it.", p.model)
			return true, false
		}
		return false, false
	}
	if signatureRefused(failure) {
		if len(p.thinking) == 0 {
			log.Warn().
				Msg("Anthropic rejected a thinking signature, but none were tracked; retrying without thinking blocks")
			return true, true
		}
		c.r.rejected.add(p.request.SessionID, p.thinking)
		log.Warn().Msgf("Anthropic rejected %s; retrying without them for this session",
			strs.Count(len(p.thinking), "replayed thinking signature"))
		return true, false
	}
	return false, false
}

// stream executes a single streaming attempt and returns (response, deliveredAnyOutput, err).
func (c *client) stream(ctx context.Context, p *prepared, fn provider.StreamFunc) (*provider.Response, bool, error) {
	address, payload, err := p.target(true)
	if err != nil {
		return nil, false, err
	}
	timeouts := p.limits.Stream(ctx)
	watch := &transport.Watch{Timeouts: timeouts, Model: p.model, Tokens: p.tokens, Emit: fn, Known: p.knowledge}
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	call, err := c.request(attempt, p, address, payload, true)
	if err != nil {
		return nil, false, err
	}
	call = transport.Pin(call, p.call, p.spec, p.hosted)
	stop := watch.Headers(cancel)
	response, err := transport.Send(c.r.pool.Client(p.settings, timeouts.Connect, false), call, payload, true)
	stop()
	sent := func(err error) error { return &transport.SentError{URL: address, Bytes: len(payload), Err: err} }
	if err != nil {
		return nil, false, p.refused.Transport(ctx, sent(watch.Failed(ctx, err)))
	}
	defer response.Body.Close()
	opened(fn, response)
	if attempt.Err() != nil {
		return nil, false, p.refused.Transport(ctx, sent(watch.Failed(ctx, attempt.Err())))
	}
	if err := inflate(response); err != nil {
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return nil, false, c.refusal(p, response, nil)
		}
		return nil, false, p.refused.Transport(ctx, sent(err))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
		return nil, false, c.refusal(p, response, data)
	}
	kind := strings.ToLower(response.Header.Get("Content-Type"))
	if strings.Contains(kind, "application/json") && !strings.Contains(kind, "event-stream") && p.where != onBedrock {
		data, err := transport.ReadReply(response.Body, response.Header)
		if err != nil {
			if stream, ok := errors.AsType[*transport.StreamError](err); ok {
				return nil, false, p.refused.Stream(stream)
			}
			return nil, false, p.refused.Transport(ctx, sent(err))
		}
		var message map[string]any
		if json.Unmarshal(data, &message) != nil {
			return nil, false, p.refused.Stream(transport.FrameError(string(data), response.Header))
		}
		if object, ok := message["error"]; ok && object != nil {
			return nil, false, p.refused.HTTP(response.StatusCode, data, response.Header)
		}
		log.Info().Msgf("Streaming request returned JSON instead of SSE; switching %s/%s to non-streaming for this session.",
			c.route.Provider, c.route.Model)
		c.r.unstreamed.Store(c.key(), true)
		reply, err := c.normalize(p, message, response.Header, response.StatusCode)
		if err != nil {
			return nil, false, err
		}
		return reply, false, transport.Replay(reply, fn)
	}
	s := &stream{c: c, p: p, fn: fn, acc: newAccumulator(), header: response.Header.Clone(), status: response.StatusCode, writing: map[int]bool{}}
	next := transport.NewEvents(response.Body).Next
	if p.where == onBedrock {
		next = bedrockEvents(response.Body, response.Header)
	}
	if err := watch.Run(ctx, next, s.frame); err != nil {
		return nil, s.delivered, c.failed(ctx, p, sent, err)
	}
	reply, err := s.finish()
	return reply, s.delivered, err
}

// failed classifies a stream failure into an APIError or returns the consumer error directly.
func (c *client) failed(ctx context.Context, p *prepared, sent func(error) error, err error) error {
	if stop, ok := errors.AsType[*stopped](err); ok {
		return stop.err
	}
	if stream, ok := errors.AsType[*transport.StreamError](err); ok {
		return p.refused.Stream(stream)
	}
	if order, ok := errors.AsType[*orderError](err); ok {
		return p.refused.Empty(order.Error(), order)
	}
	if _, ok := errors.AsType[*provider.APIError](err); ok {
		return err
	}
	return p.refused.Transport(ctx, sent(err))
}

// refusal classifies an HTTP error response and converts fast-mode capacity errors into slowError.
func (c *client) refusal(p *prepared, response *http.Response, data []byte) error {
	failure := p.refused.HTTP(response.StatusCode, data, response.Header)
	// Fall back to the standard deployment when the fast deployment rejects or has no capacity.
	switch response.StatusCode {
	case http.StatusNotFound, http.StatusBadRequest, http.StatusTooManyRequests:
		if p.deployed {
			return &slowError{failure: failure}
		}
	}
	if response.StatusCode == http.StatusTooManyRequests && p.fast {
		for _, name := range fastLimits {
			if strings.TrimSpace(response.Header.Get(name)) == "0" {
				return &slowError{failure: failure}
			}
		}
	}
	return failure
}

// complete runs a non-streaming request under quiet-request timeouts.
func (c *client) complete(ctx context.Context, p *prepared, fn provider.StreamFunc) (*provider.Response, error) {
	address, payload, err := p.target(false)
	if err != nil {
		return nil, err
	}
	timeouts := p.limits.Stream(ctx)
	watch := &transport.Watch{Timeouts: p.limits.Quiet(ctx, p.call.Ask.Requested(), p.hops), Model: p.model, Tokens: p.tokens, Emit: fn,
		Known: p.knowledge}
	response, err := transport.Await(ctx, watch, func(ctx context.Context) (*provider.Response, error) {
		return c.once(ctx, p, address, payload, timeouts, watch.Tell)
	})
	if err != nil {
		return nil, err
	}
	return response, transport.Replay(response, fn)
}

// opened emits EventOpened with the response headers before checking HTTP status.
func opened(fn provider.StreamFunc, response *http.Response) {
	if fn != nil {
		_ = fn(provider.StreamEvent{Kind: provider.EventOpened, Header: response.Header})
	}
}

// gzipReadCloser closes both the gzip reader and the underlying HTTP response body.
type gzipReadCloser struct {
	io.Reader
	zipped io.Closer
	body   io.Closer
}

func (g *gzipReadCloser) Close() error {
	return errors.Join(g.zipped.Close(), g.body.Close())
}

// inflate decompresses gzipped response bodies when the client left Content-Encoding intact.
func inflate(response *http.Response) error {
	if response.Uncompressed || !strings.EqualFold(strings.TrimSpace(response.Header.Get("Content-Encoding")), "gzip") {
		return nil
	}
	body := response.Body
	reader, err := gzip.NewReader(body)
	if err != nil {
		return fmt.Errorf("Failed to decompress gzip response: %w", err)
	}
	response.Body = &gzipReadCloser{Reader: reader, zipped: reader, body: body}
	return nil
}

// once sends a single non-streaming request and normalizes the response.
func (c *client) once(ctx context.Context, p *prepared, address string, payload []byte, timeouts transport.Timeouts,
	fn provider.StreamFunc) (*provider.Response, error) {
	message, response, err := c.whole(ctx, p, address, payload, timeouts, fn)
	if err != nil {
		return nil, err
	}
	return c.normalize(p, message, response.Header, response.StatusCode)
}

// whole sends a non-streaming request, reads the response body, and returns the parsed JSON message.
func (c *client) whole(ctx context.Context, p *prepared, address string, payload []byte, timeouts transport.Timeouts,
	fn provider.StreamFunc) (map[string]any, *http.Response, error) {
	limit := timeouts.Request
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	call, err := c.request(bounded, p, address, payload, false)
	if err != nil {
		return nil, nil, err
	}
	timedOut := func(err error) error {
		if ctx.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded) {
			return &transport.TimeoutError{Phase: transport.PhaseRead, Err: fmt.Errorf("Request exceeded timeout of %s.", strs.Span(max(limit.Round(time.Second), time.Second)))}
		}
		return err
	}
	call = transport.Pin(call, p.call, p.spec, p.hosted)
	response, err := transport.Send(c.r.pool.Client(p.settings, timeouts.Connect, false), call, payload, false)
	if err != nil {
		return nil, nil, p.refused.Transport(ctx, transport.Timed(timedOut(err), transport.PhaseConnect))
	}
	defer response.Body.Close()
	opened(fn, response)
	if err := inflate(response); err != nil {
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return nil, nil, c.refusal(p, response, nil)
		}
		return nil, nil, p.refused.Transport(ctx, transport.Timed(err, transport.PhaseRead))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
		return nil, nil, c.refusal(p, response, data)
	}
	data, err := transport.ReadReply(response.Body, response.Header)
	if err != nil {
		if stream, ok := errors.AsType[*transport.StreamError](err); ok {
			return nil, nil, p.refused.Stream(stream)
		}
		return nil, nil, p.refused.Transport(ctx, transport.Timed(timedOut(err), transport.PhaseRead))
	}
	var message map[string]any
	if err := json.Unmarshal(data, &message); err != nil {
		failure := p.refused.HTTP(response.StatusCode, data, response.Header)
		failure.Message = "Provider returned a non-JSON message body: " + transport.FrameError(string(data), nil).Text
		failure.Err = err
		return nil, nil, failure
	}
	transport.ExactFields(message, data, "input")
	if object, ok := message["error"]; ok && object != nil && message["type"] == "error" {
		return nil, nil, p.refused.HTTP(response.StatusCode, data, response.Header)
	}
	return message, response, nil
}

// request builds a signed HTTP POST request, pinning cache slots and disabling response caches when requested.
func (c *client) request(ctx context.Context, p *prepared, address string, payload []byte, stream bool) (*http.Request, error) {
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	call.Header = p.header.Clone()
	if stream && p.where == direct {
		call.Header.Set("Accept", "text/event-stream")
	}
	if p.where == onBedrock && stream {
		call.Header.Set("Accept", "application/vnd.amazon.eventstream")
	}
	if slot := c.r.registry.SlotKeyed(c.route, p.call.Facts); slot != "" {
		if key := slotKey(p.call); key != "" {
			call.Header.Set(slot, key)
		}
	}
	if p.call.Fresh {
		uncached(call.Header, p.spec, p.hosted)
	}
	if c.route.Sign != nil {
		if err := c.route.Sign(call, payload); err != nil {
			return nil, fmt.Errorf("Failed to sign request for %s: %w", c.route.Provider, err)
		}
	}
	return call, nil
}

// uncached sets the headers that each kind given declares to keep a request out of its response cache
func uncached(h http.Header, kinds ...provider.Spec) {
	for _, kind := range kinds {
		for name, value := range kind.ResponseCacheOff {
			h.Set(name, value)
		}
	}
}

// forkJoin separates a fork tag from its parent cache scope.
const forkJoin = "::"

// slotKey returns the cache-slot key, preferring a fork's own scope over affinity.
func slotKey(call *provider.Call) string {
	if strings.Contains(call.Scope, forkJoin) {
		return call.Scope
	}
	return call.Affinity
}
