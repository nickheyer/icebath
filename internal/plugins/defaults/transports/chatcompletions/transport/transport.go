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
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/transport/chat"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Minimum interval between non-streaming 5xx fallback probes for the same session and route.
const unmaskWindow = time.Minute

type registrant struct {
	config    *config.Config
	providers *provider.Registry
	models    *models.Models
	builder   *chat.Builder
	// Per-endpoint and per-route capabilities learned at runtime: rejected stream_options, non-streaming routes,
	// and recent 5xx unmask timestamps.
	refused    *sync.Map
	unstreamed *sync.Map
	unmasked   *sync.Map
	pool       *transport.Pool
}

func newRegistrant(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, m *models.Models) *registrant {
	return &registrant{config: cfg, providers: providers, models: m, builder: chat.NewBuilder(registry, cfg, providers, m),
		refused: &sync.Map{}, unstreamed: &sync.Map{}, unmasked: &sync.Map{}, pool: &transport.Pool{}}
}

func Register(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, m *models.Models) {
	registry.Register(newRegistrant(registry, cfg, providers, m))
}

// Rebuild closes pooled connections after a transient transport failure on a chat completions route.
func (r *registrant) Rebuild(route provider.Route) bool {
	return route.Mode == provider.ModeChatCompletions && r.pool.Reset()
}

func (r *registrant) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
			if strings.TrimSpace(route.BaseURL) == "" {
				return nil, fmt.Errorf("%s is missing a Base URL for %s. Configure it in /providers.", route.Provider, route.Model)
			}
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

// Replayed returns estimated reasoning tokens replayed for each message in request.Messages.
func (c *client) Replayed(ctx context.Context, request *provider.Request) []int {
	return c.r.builder.Replayed(ctx, c.route, request)
}

// key identifies a route for per-session streaming fallback state.
func (c *client) key() string {
	return c.route.Provider + "\x00" + c.route.Model + "\x00" + strings.TrimRight(c.route.BaseURL, "/")
}

// Stream executes a request, handling flex-tier retries and fallback to standard tier when the provider refuses flex.
func (c *client) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	var slower transport.Slower
	known := c.r.builder.Know(ctx, c.route, request)
	for asked := request; ; {
		var sent map[string]any
		response, err := transport.Resend(ctx, known, fn, func(fn provider.StreamFunc) (*provider.Response, map[string]any, error) {
			response, body, err := c.tier(ctx, asked, known, slower.Refused(), fn)
			sent = body
			return response, body, err
		})
		if err == nil && response != nil {
			chat.Shortened(known, sent, response.Usage)
			if slower.Refused() {
				response.Refused = "flex"
			}
		}
		if err == nil || ctx.Err() != nil {
			return response, err
		}
		// Inspect the built request body because provider settings and extra_body can also supply the service tier.
		view := *asked
		view.Extra = sent
		again, stopped := slower.Again(ctx, err, &view, cmp.Or(c.route.Provider, "The provider"), known, fn)
		if stopped != nil {
			return nil, stopped
		}
		if again == nil {
			return nil, err
		}
		if slower.Refused() {
			usual := *asked
			usual.Extra = known.Facts.WithoutTier(asked.Extra)
			asked = &usual
		}
	}
}

// tier builds and dispatches a request at either the requested tier or the standard tier (when usual is true).
func (c *client) tier(ctx context.Context, request *provider.Request, known *transport.Model, usual bool, fn provider.StreamFunc) (
	*provider.Response, map[string]any, error) {
	p, err := c.r.builder.BuildWith(ctx, c.route, request, known, usual)
	if err != nil {
		return nil, nil, err
	}
	response, err := c.sent(ctx, p, fn)
	return response, p.Body(), err
}

// sent dispatches the request with streaming and retries on recoverable stream_options, grammar, or streaming incompatibilities.
func (c *client) sent(ctx context.Context, p *chat.Built, fn provider.StreamFunc) (*provider.Response, error) {
	if _, off := c.r.unstreamed.Load(c.key()); off {
		return c.complete(ctx, p, fn)
	}
	for attempt := 0; ; attempt++ {
		response, delivered, err := c.stream(ctx, p, fn)
		if err == nil || delivered || ctx.Err() != nil {
			return response, err
		}
		failure, _ := errors.AsType[*provider.APIError](err)
		if _, already := c.r.refused.Load(c.base()); attempt == 0 && !already && failure != nil && rejectsStreamOptions(failure) {
			c.r.refused.Store(c.base(), true)
			log.Info().Msgf("Endpoint rejected stream_options (HTTP %d), retrying without them for this client.", failure.StatusCode)
			continue
		}
		// Strip regex patterns and formats from tool schemas if the server fails to compile a grammar.
		if attempt < 2 && failure != nil && chat.RefusesGrammar(failure) {
			if plain, changed := chat.Grammarless(p.Body()); changed {
				c.r.builder.MarkGrammarless(c.base())
				p.SetBody(plain, p.Known().Tokens(plain))
				log.Info().Msgf("Server could not compile tool schema grammar (HTTP %d), retrying without patterns and formats.",
					failure.StatusCode)
				transport.Say(fn, provider.EventStatus, "Server rejected tool argument schema patterns. Retrying without them.")
				continue
			}
		}
		if !p.Progress() {
			if stream, ok := errors.AsType[*transport.StreamError](err); ok && streamCode(stream) == transport.CodeEmptyFrame {
				c.r.unstreamed.Store(c.key(), true)
				log.Warn().Msgf("Stream returned an empty SSE frame before any delta, switching %s/%s to non-streaming for this session.",
					cmp.Or(c.route.Provider, "unknown"), cmp.Or(c.route.Model, "unknown"))
				transport.Say(fn, provider.EventStatus, "Provider returned an empty stream frame. Retrying with non-streaming responses for this session.")
				return c.complete(ctx, p, fn)
			}
			if failure != nil && unsupportedStreaming(failure) {
				c.r.unstreamed.Store(c.key(), true)
				transport.Say(fn, provider.EventStatus, "This model does not support streaming here. Using non-streaming responses instead.")
				return c.complete(ctx, p, fn)
			}
			if response, done, err := c.unmask(ctx, p, fn, failure, err); done {
				return response, err
			}
		}
		return nil, err
	}
}

// unmask issues a single non-streaming probe after a pre-output streaming 5xx error (at most once per minute per session)
// to uncover an underlying 4xx error or recover from transient streaming failures.
func (c *client) unmask(ctx context.Context, p *chat.Built, fn provider.StreamFunc, failure *provider.APIError, cause error) (*provider.Response,
	bool, error) {
	if failure == nil || failure.StatusCode < 500 {
		return nil, false, cause
	}
	key := p.Request().SessionID + "\x00" + c.key()
	if at, ok := c.r.unmasked.Load(key); ok && time.Since(at.(time.Time)) < unmaskWindow {
		return nil, false, cause
	}
	c.r.unmasked.Store(key, time.Now())
	response, err := c.complete(ctx, p, openings(fn))
	if err != nil {
		if ctx.Err() != nil {
			return nil, true, err
		}
		if probe, ok := errors.AsType[*provider.APIError](err); ok && probe.StatusCode > 0 && probe.StatusCode < 500 {
			log.Info().Err(err).Msg("Non-streaming unmask probe surfaced the underlying error")
			return nil, true, err
		}
		log.Info().Err(err).Msg("Non-streaming unmask probe failed")
		return nil, false, cause
	}
	log.Info().Msgf("Non-streaming retry succeeded after streaming 5xx for %s/%s (not latched).",
		cmp.Or(c.route.Provider, "unknown"), cmp.Or(c.route.Model, "unknown"))
	transport.Say(fn, provider.EventStatus, "Streaming failed on the provider side. Fetched the complete response instead.")
	return response, true, transport.Replay(response, fn)
}

func (c *client) base() string {
	return strings.TrimRight(c.route.BaseURL, "/")
}

// streamCode extracts the error code from a StreamError body.
func streamCode(err *transport.StreamError) string {
	object, _ := err.Body["error"].(map[string]any)
	code, _ := object["code"].(string)
	return code
}

// rejectsStreamOptions reports whether a 400/422 failure indicates the server rejected stream_options as an unsupported field.
func rejectsStreamOptions(failure *provider.APIError) bool {
	if failure.StatusCode != http.StatusBadRequest && failure.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	text := strings.ToLower(failure.Message + " " + errorText(failure.Err))
	if !strings.Contains(text, "stream_options") {
		return false
	}
	for _, phrase := range []string{"extra", "not supported", "unrecognized", "unexpected", "unknown", "not permitted", "additional propert"} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// unsupportedStreaming reports whether the provider error indicates streaming is not supported for the model.
func unsupportedStreaming(failure *provider.APIError) bool {
	text := strings.ToLower(failure.Message)
	return strings.Contains(text, "stream") && strings.Contains(text, "not supported")
}

// stream executes one streaming request and returns the response, whether any output was delivered, and any error.
func (c *client) stream(ctx context.Context, p *chat.Built, fn provider.StreamFunc) (*provider.Response, bool, error) {
	body := maps.Clone(p.Body())
	body["stream"] = true
	// Omit stream_options when refused by the endpoint, disallowed by model facts, or targeting native Gemini.
	if _, refused := c.r.refused.Load(c.base()); !refused && !p.NativeGemini() && p.Facts().Sends("stream_options") {
		body["stream_options"] = map[string]any{"include_usage": true}
	} else {
		delete(body, "stream_options")
	}
	if _, set := body["return_progress"]; p.Progress() && !set {
		body["return_progress"] = true
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, false, fmt.Errorf("failed to build provider request: %w", err)
	}
	timeouts := p.Limits().Stream(ctx)
	if p.Facts().AskedTier(body) == "flex" {
		timeouts = timeouts.Flex()
	}
	watch := &transport.Watch{Timeouts: timeouts, Model: p.Request().Model, Tokens: p.Tokens(), Emit: fn, Known: p.Known()}
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	call, err := c.request(attempt, p, payload)
	if err != nil {
		return nil, false, err
	}
	spec, hosted := p.Kinds()
	call = transport.Pin(call, p.Call(), spec, hosted)
	stop := watch.Headers(cancel)
	response, err := transport.Send(c.r.pool.Client(p.Settings(), timeouts.Connect, true), call, payload, true)
	stop()
	sent := func(err error) error { return &transport.SentError{URL: p.URL(), Bytes: len(payload), Err: err} }
	if err != nil {
		return nil, false, p.Refused().Transport(ctx, sent(watch.Failed(ctx, err)))
	}
	defer response.Body.Close()
	opened(fn, response)
	if attempt.Err() != nil {
		return nil, false, p.Refused().Transport(ctx, sent(watch.Failed(ctx, attempt.Err())))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
		return nil, false, p.Refused().HTTP(response.StatusCode, data, response.Header)
	}
	reader, closer, err := decoded(response)
	if err != nil {
		return nil, false, p.Refused().Transport(ctx, sent(err))
	}
	if closer != nil {
		defer closer.Close()
	}
	kind := strings.ToLower(response.Header.Get("Content-Type"))
	if strings.Contains(kind, "application/json") && !strings.Contains(kind, "event-stream") {
		return c.final(ctx, p, fn, reader, response)
	}
	s := p.Stream(fn, response.Header, response.StatusCode, watch, transport.Reading(ctx))
	events := transport.NewEvents(reader)
	if err := watch.Run(ctx, events.Next, s.Frame); err != nil {
		return nil, s.Delivered(), failed(ctx, p, sent, err)
	}
	reply, err := s.Finish()
	if err != nil {
		return nil, s.Delivered(), failed(ctx, p, sent, err)
	}
	return reply, s.Delivered(), nil
}

// failed normalizes stream consumer aborts, SSE errors, API errors, and transport errors.
func failed(ctx context.Context, p *chat.Built, sent func(error) error, err error) error {
	if unwrapped := chat.Unstopped(err); unwrapped != err {
		return unwrapped
	}
	if stream, ok := errors.AsType[*transport.StreamError](err); ok {
		return p.Refused().Stream(stream)
	}
	if _, ok := errors.AsType[*provider.APIError](err); ok {
		return err
	}
	return p.Refused().Transport(ctx, sent(err))
}

// final parses a non-streaming JSON payload returned to a streaming request and disables streaming for the route.
func (c *client) final(ctx context.Context, p *chat.Built, fn provider.StreamFunc, reader io.Reader, response *http.Response) (*provider.Response,
	bool, error) {
	data, err := transport.ReadReply(reader, response.Header)
	if err != nil {
		if stream, ok := errors.AsType[*transport.StreamError](err); ok {
			return nil, false, p.Refused().Stream(stream)
		}
		return nil, false, p.Refused().Transport(ctx, err)
	}
	var payload map[string]any
	if json.Unmarshal(data, &payload) != nil {
		return nil, false, p.Refused().Stream(transport.FrameError(string(data), response.Header))
	}
	if err := embeddedError(p, payload, data, response); err != nil {
		return nil, false, err
	}
	log.Info().Msgf("Streaming request returned a single JSON response instead of an event stream, switching %s/%s to non-streaming for this session.",
		cmp.Or(c.route.Provider, "unknown"), cmp.Or(c.route.Model, "unknown"))
	c.r.unstreamed.Store(c.key(), true)
	reply, err := p.Reply(payload, response.Header, response.StatusCode)
	if err != nil {
		return nil, false, err
	}
	return reply, false, transport.Replay(reply, fn)
}

// opened emits EventOpened with response headers before status validation so rate limits on error responses are captured.
func opened(fn provider.StreamFunc, response *http.Response) {
	if fn != nil {
		_ = fn(provider.StreamEvent{Kind: provider.EventOpened, Header: response.Header})
	}
}

// openings forwards only EventOpened events when probing without exposing output deltas.
func openings(fn provider.StreamFunc) provider.StreamFunc {
	if fn == nil {
		return nil
	}
	return func(event provider.StreamEvent) error {
		if event.Kind != provider.EventOpened {
			return nil
		}
		return fn(event)
	}
}

// embeddedError inspects a 2xx JSON body for an embedded error field and classifies it.
func embeddedError(p *chat.Built, payload map[string]any, data []byte, response *http.Response) error {
	object, ok := payload["error"]
	if !ok || chat.Empty(object) {
		return nil
	}
	if inner, isMap := object.(map[string]any); isMap && len(inner) == 0 {
		return nil
	}
	status := transport.PayloadStatus(payload)
	if status < 400 && response.StatusCode >= 400 {
		status = response.StatusCode
	}
	if status >= 400 {
		return p.Refused().HTTP(status, data, response.Header)
	}
	inner, isMap := object.(map[string]any)
	if !isMap {
		inner = map[string]any{"message": fmt.Sprint(object)}
	}
	return p.Refused().Stream(&transport.StreamError{
		Body:   transport.ErrorBody(inner, 0),
		Text:   string(data),
		Header: response.Header,
	})
}

// decoded returns a gzip-decompressed reader and closer when Content-Encoding is gzip.
func decoded(response *http.Response) (io.Reader, io.Closer, error) {
	if strings.EqualFold(response.Header.Get("Content-Encoding"), "gzip") {
		zr, err := gzip.NewReader(response.Body)
		if err != nil {
			return nil, nil, err
		}
		return zr, zr, nil
	}
	return response.Body, nil, nil
}

// complete executes a non-streaming request under the quiet-request timeout budget.
func (c *client) complete(ctx context.Context, p *chat.Built, fn provider.StreamFunc) (*provider.Response, error) {
	body := maps.Clone(p.Body())
	delete(body, "stream")
	delete(body, "stream_options")
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("failed to build provider request: %w", err)
	}
	timeouts, quiet := p.Limits().Stream(ctx), p.Limits().Quiet(ctx, p.Ask().Requested(), p.Hops())
	if p.Facts().AskedTier(body) == "flex" {
		timeouts, quiet = timeouts.Flex(), quiet.Flex()
	}
	watch := &transport.Watch{Timeouts: quiet, Model: p.Request().Model, Tokens: p.Tokens(), Emit: fn, Known: p.Known()}
	response, err := transport.Await(ctx, watch, func(ctx context.Context) (*provider.Response, error) {
		return c.once(ctx, p, payload, timeouts, watch.Tell)
	})
	if err != nil {
		return nil, err
	}
	return response, transport.Replay(response, fn)
}

// once sends one non-streaming request and parses the returned completion payload.
func (c *client) once(ctx context.Context, p *chat.Built, payload []byte, timeouts transport.Timeouts, fn provider.StreamFunc) (*provider.Response,
	error) {
	reply, response, err := c.whole(ctx, p, payload, timeouts, fn)
	if err != nil {
		return nil, err
	}
	return p.Reply(reply, response.Header, response.StatusCode)
}

// whole sends a single non-streaming HTTP request and returns the decoded JSON completion object and HTTP response.
func (c *client) whole(ctx context.Context, p *chat.Built, payload []byte, timeouts transport.Timeouts, fn provider.StreamFunc) (map[string]any,
	*http.Response, error) {
	limit := timeouts.Request
	connect := 30 * time.Second
	if timeouts.Configured {
		connect = min(limit, time.Minute)
	}
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	call, err := c.request(bounded, p, payload)
	if err != nil {
		return nil, nil, err
	}
	timedOut := func(err error) error {
		if ctx.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded) {
			return &transport.TimeoutError{Phase: transport.PhaseRead, Err: fmt.Errorf("Request exceeded timeout of %s.", strs.Span(max(limit.Round(time.Second), time.Second)))}
		}
		return err
	}
	spec, hosted := p.Kinds()
	call = transport.Pin(call, p.Call(), spec, hosted)
	response, err := transport.Send(c.r.pool.Client(p.Settings(), connect, true), call, payload, false)
	if err != nil {
		return nil, nil, p.Refused().Transport(ctx, transport.Timed(timedOut(err), transport.PhaseConnect))
	}
	defer response.Body.Close()
	opened(fn, response)
	reader, closer, err := decoded(response)
	if err != nil {
		return nil, nil, p.Refused().Transport(ctx, err)
	}
	if closer != nil {
		defer closer.Close()
	}
	data, err := transport.ReadReply(reader, response.Header)
	if err != nil {
		if stream, ok := errors.AsType[*transport.StreamError](err); ok {
			return nil, nil, p.Refused().Stream(stream)
		}
		return nil, nil, p.Refused().Transport(ctx, transport.Timed(timedOut(err), transport.PhaseRead))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, nil, p.Refused().HTTP(response.StatusCode, data, response.Header)
	}
	var reply map[string]any
	if err := json.Unmarshal(data, &reply); err != nil {
		failure := p.Refused().HTTP(response.StatusCode, data, response.Header)
		failure.Message = "Provider returned a non-JSON completion body: " + strings.TrimSpace(transport.FrameError(string(data), nil).Text)
		failure.Err = err
		return nil, nil, failure
	}
	if err := embeddedError(p, reply, data, response); err != nil {
		return nil, nil, err
	}
	return reply, response, nil
}

// request constructs and optionally signs the HTTP POST request for payload.
func (c *client) request(ctx context.Context, p *chat.Built, payload []byte) (*http.Request, error) {
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL(), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	call.Header = p.Header().Clone()
	if c.route.Sign != nil {
		if err := c.route.Sign(call, payload); err != nil {
			return nil, fmt.Errorf("failed to sign request for %s: %w", c.route.Provider, err)
		}
	}
	return call, nil
}
