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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Carrier of the replies of this API in a stored message
const carrier = string(provider.ModeChatCompletions)

// Window in which a stream a server error broke is asked again without streaming once per session
const unmaskWindow = time.Minute

type registrant struct {
	config    *config.Config
	providers *provider.Registry
	models    *models.Models
	// What endpoints showed they can't take, remembered from then on: stream_options by base URL, streaming by route, when a session last
	// had a streamed server error asked again without streaming, and the patterns and formats of tools' schemas by base URL
	refused     *sync.Map
	unstreamed  *sync.Map
	unmasked    *sync.Map
	grammarless *sync.Map
	pool        *transport.Pool
	registry    *transport.Registry
}

func newRegistrant(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, m *models.Models) *registrant {
	return &registrant{config: cfg, providers: providers, models: m, refused: &sync.Map{}, unstreamed: &sync.Map{}, unmasked: &sync.Map{},
		grammarless: &sync.Map{}, pool: &transport.Pool{}, registry: registry}
}

func Register(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, m *models.Models) {
	registry.Register(newRegistrant(registry, cfg, providers, m))
}

// Rebuild closes the pooled connections of the wire after a transient transport failure on a route of its mode, so the next request dials
// new ones. false when the route is not the wire's or the pool held none
func (r *registrant) Rebuild(route provider.Route) bool {
	return route.Mode == provider.ModeChatCompletions && r.pool.Reset()
}

func (r *registrant) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
			if strings.TrimSpace(route.BaseURL) == "" {
				return nil, fmt.Errorf("%s has no address for %s. Set its Base URL in /providers.", route.Provider, route.Model)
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

// Key of the route whose streaming a server turned down
func (c *client) key() string {
	return c.route.Provider + "\x00" + c.route.Model + "\x00" + strings.TrimRight(c.route.BaseURL, "/")
}

// Streams one request: one that asked for the flex tier on a platform that never falls back from it by itself, as Microsoft Foundry does
// not, waits out a short wait its refusal asks or goes at the usual tier, its answer saying so in Refused
func (c *client) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	var slower transport.Slower
	known := transport.Know(ctx, c.r.models, cmp.Or(request.Config, c.r.config), c.route, request.Model)
	for asked := request; ; {
		var sent map[string]any
		response, err := transport.Resend(ctx, known, fn, func(fn provider.StreamFunc) (*provider.Response, map[string]any, error) {
			response, body, err := c.tier(ctx, asked, known, slower.Refused(), fn)
			sent = body
			return response, body, err
		})
		if err == nil && response != nil {
			shortened(known, sent, response.Usage)
			if slower.Refused() {
				response.Refused = "flex"
			}
		}
		if err == nil || ctx.Err() != nil {
			return response, err
		}
		// The tier is read from the body sent, which holds the fields that the provider's settings and extra_body add as well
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

// One request at the tier it asks, built from what is known of its model and sent again where a refusal of how it is streamed can be
// fixed, every tier field left out when it goes at the usual tier. With the body it last sent
func (c *client) tier(ctx context.Context, request *provider.Request, known *transport.Model, usual bool, fn provider.StreamFunc) (
	*provider.Response, map[string]any, error) {
	p, err := c.build(ctx, request, known, usual)
	if err != nil {
		return nil, nil, err
	}
	response, err := c.sent(ctx, p, fn)
	return response, p.body, err
}

// sent sends the prepared request, streamed unless the route can't stream, and sends it again where a refusal of how it is streamed can be
// fixed.
func (c *client) sent(ctx context.Context, p *prepared, fn provider.StreamFunc) (*provider.Response, error) {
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
			log.Info().Msgf("Endpoint rejected stream_options (HTTP %d), so it is retried without them for this client.", failure.StatusCode)
			continue
		}
		// A server that can't make a grammar of a tool's schema, or turns down a pattern in it, takes it without its regular expressions and
		// formats, from then on
		if attempt < 2 && failure != nil && refusesGrammar(failure) {
			if plain, changed := grammarless(p.body); changed {
				c.r.grammarless.Store(c.base(), true)
				p.body, p.tokens = plain, p.known.Tokens(plain)
				log.Info().Msgf("The server could not make a grammar from the tools' schemas (HTTP %d), so they are sent without patterns "+
					"and formats.", failure.StatusCode)
				transport.Say(fn, provider.EventStatus, "The server could not follow the tools' argument patterns, so the tools are sent "+
					"without them. Trying again.")
				continue
			}
		}
		if !p.progress {
			if stream, ok := errors.AsType[*transport.StreamError](err); ok && streamCode(stream) == transport.CodeEmptyFrame {
				c.r.unstreamed.Store(c.key(), true)
				log.Warn().Msgf("Provider stream returned an empty SSE frame (keepalive, no payload) before any delta, so %s/%s switches "+
					"to non-streaming for this session.", cmp.Or(c.route.Provider, "unknown"), cmp.Or(c.route.Model, "unknown"))
				transport.Say(fn, provider.EventStatus, "The provider's reply had an empty piece, so this session gets complete replies instead of "+
					"streamed replies. Trying again.")
				return c.complete(ctx, p, fn)
			}
			if failure != nil && unsupportedStreaming(failure) {
				c.r.unstreamed.Store(c.key(), true)
				transport.Say(fn, provider.EventStatus, "This model can't stream its replies here, so they arrive complete instead.")
				return c.complete(ctx, p, fn)
			}
			if response, done, err := c.unmask(ctx, p, fn, failure, err); done {
				return response, err
			}
		}
		return nil, err
	}
}

// unmask sends one non-streaming request after a server error broke the stream before any output, at most once a minute per session. It
// returns that request's answer when there is an answer, or its refusal when the refusal gives the cause. When its bool result is false,
// the stream's error is kept
func (c *client) unmask(ctx context.Context, p *prepared, fn provider.StreamFunc, failure *provider.APIError, cause error) (*provider.Response,
	bool, error) {
	if failure == nil || failure.StatusCode < 500 {
		return nil, false, cause
	}
	key := p.request.SessionID + "\x00" + c.key()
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
	log.Info().Msgf("Streaming 5xx re-issued non-streaming successfully for %s/%s (not latched: the 5xx may be transient).",
		cmp.Or(c.route.Provider, "unknown"), cmp.Or(c.route.Model, "unknown"))
	transport.Say(fn, provider.EventStatus, "Streaming the reply failed on the provider's side, so it arrived complete instead.")
	return response, true, transport.Replay(response, fn)
}

func (c *client) base() string {
	return strings.TrimRight(c.route.BaseURL, "/")
}

// Code of the error object a stream error carries
func streamCode(err *transport.StreamError) string {
	object, _ := err.Body["error"].(map[string]any)
	code, _ := object["code"].(string)
	return code
}

// Whether an endpoint refused the request for its stream_options, as some take it for an unknown field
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

// Whether the provider said it streams nothing for the model
func unsupportedStreaming(failure *provider.APIError) bool {
	text := strings.ToLower(failure.Message)
	return strings.Contains(text, "stream") && strings.Contains(text, "not supported")
}

// One streamed attempt: the reply, whether any of it reached the user, and the error that ended it
func (c *client) stream(ctx context.Context, p *prepared, fn provider.StreamFunc) (*provider.Response, bool, error) {
	body := maps.Clone(p.body)
	body["stream"] = true
	// stream_options is left out where the address refused it, where a source states or a refusal taught the model takes no stream_options,
	// and on the native Gemini address
	if _, refused := c.r.refused.Load(c.base()); !refused && !p.nativeGemini && p.call.Facts.Sends("stream_options") {
		body["stream_options"] = map[string]any{"include_usage": true}
	} else {
		delete(body, "stream_options")
	}
	if _, set := body["return_progress"]; p.progress && !set {
		body["return_progress"] = true
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, false, fmt.Errorf("The request to the provider could not be built: %w", err)
	}
	timeouts := p.limits.Stream(ctx)
	if p.call.Facts.AskedTier(body) == "flex" {
		timeouts = timeouts.Flex()
	}
	watch := &transport.Watch{Timeouts: timeouts, Model: p.request.Model, Tokens: p.tokens, Emit: fn, Known: p.known}
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	call, err := c.request(attempt, p, payload)
	if err != nil {
		return nil, false, err
	}
	call = transport.Pin(call, p.call, p.spec, p.hosted)
	stop := watch.Headers(cancel)
	response, err := transport.Send(c.r.pool.Client(p.settings, timeouts.Connect, true), call, payload, true)
	stop()
	sent := func(err error) error { return &transport.SentError{URL: p.url, Bytes: len(payload), Err: err} }
	if err != nil {
		return nil, false, p.refused.Transport(ctx, sent(watch.Failed(ctx, err)))
	}
	defer response.Body.Close()
	opened(fn, response)
	if attempt.Err() != nil {
		return nil, false, p.refused.Transport(ctx, sent(watch.Failed(ctx, attempt.Err())))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
		return nil, false, p.refused.HTTP(response.StatusCode, data, response.Header)
	}
	reader, err := decoded(response)
	if err != nil {
		return nil, false, p.refused.Transport(ctx, sent(err))
	}
	kind := strings.ToLower(response.Header.Get("Content-Type"))
	if strings.Contains(kind, "application/json") && !strings.Contains(kind, "event-stream") {
		return c.final(ctx, p, fn, reader, response)
	}
	s := newStream(c, p, fn, response)
	s.watch, s.hear = watch, transport.Reading(ctx)
	events := transport.NewEvents(reader)
	if err := watch.Run(ctx, events.Next, s.frame); err != nil {
		return nil, s.delivered, failed(ctx, p, sent, err)
	}
	reply, err := s.finish()
	if err != nil {
		return nil, s.delivered, failed(ctx, p, sent, err)
	}
	return reply, s.delivered, nil
}

// Error of a stream as its caller reads it: the consumer's own error as it was, a provider's error in the stream as its refusal, a failure of
// the connection classified
func failed(ctx context.Context, p *prepared, sent func(error) error, err error) error {
	if stop, ok := errors.AsType[*stopped](err); ok {
		return stop.err
	}
	if stream, ok := errors.AsType[*transport.StreamError](err); ok {
		return p.refused.Stream(stream)
	}
	if _, ok := errors.AsType[*provider.APIError](err); ok {
		return err
	}
	return p.refused.Transport(ctx, sent(err))
}

// Answer to a streamed request that came back whole: its error, otherwise the reply, with streaming off for the route from then on
func (c *client) final(ctx context.Context, p *prepared, fn provider.StreamFunc, reader io.Reader, response *http.Response) (*provider.Response,
	bool, error) {
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, false, p.refused.Transport(ctx, err)
	}
	var payload map[string]any
	if json.Unmarshal(data, &payload) != nil {
		return nil, false, p.refused.Stream(transport.FrameError(string(data), response.Header))
	}
	if object, ok := payload["error"]; ok && object != nil {
		if inner, ok := object.(map[string]any); !ok || len(inner) > 0 {
			return nil, false, p.refused.HTTP(response.StatusCode, data, response.Header)
		}
	}
	log.Info().Msgf("Streaming request returned a final response object instead of an iterator, so %s/%s switches to non-streaming for "+
		"this session.", cmp.Or(c.route.Provider, "unknown"), cmp.Or(c.route.Model, "unknown"))
	c.r.unstreamed.Store(c.key(), true)
	reply, err := c.reply(p, payload, response.Header, response.StatusCode)
	if err != nil {
		return nil, false, err
	}
	return reply, false, transport.Replay(reply, fn)
}

// opened tells the consumer of a request that the provider's answer arrived, with its headers, before its status is judged, so the rate
// limits a refusal states are kept as well
func opened(fn provider.StreamFunc, response *http.Response) {
	if fn != nil {
		_ = fn(provider.StreamEvent{Kind: provider.EventOpened, Header: response.Header})
	}
}

// openings passes on only the opened answers of a request whose other events the user is not shown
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

// Body of an answer, inflated when the server sent it gzipped on its own
func decoded(response *http.Response) (io.Reader, error) {
	if strings.EqualFold(response.Header.Get("Content-Encoding"), "gzip") {
		return gzip.NewReader(response.Body)
	}
	return response.Body, nil
}

// One request that isn't streamed, waited on for its answer under the silent request limit
func (c *client) complete(ctx context.Context, p *prepared, fn provider.StreamFunc) (*provider.Response, error) {
	body := maps.Clone(p.body)
	delete(body, "stream")
	delete(body, "stream_options")
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("The request to the provider could not be built: %w", err)
	}
	timeouts, quiet := p.limits.Stream(ctx), p.limits.Quiet(ctx, p.call.Ask.Requested(), p.hops)
	if p.call.Facts.AskedTier(body) == "flex" {
		timeouts, quiet = timeouts.Flex(), quiet.Flex()
	}
	watch := &transport.Watch{Timeouts: quiet, Model: p.request.Model, Tokens: p.tokens, Emit: fn, Known: p.known}
	response, err := transport.Await(ctx, watch, func(ctx context.Context) (*provider.Response, error) {
		return c.once(ctx, p, payload, timeouts, watch.Tell)
	})
	if err != nil {
		return nil, err
	}
	return response, transport.Replay(response, fn)
}

// The request sent once and its whole answer read, within its time limit, its answer told to fn as it opens
func (c *client) once(ctx context.Context, p *prepared, payload []byte, timeouts transport.Timeouts, fn provider.StreamFunc) (*provider.Response,
	error) {
	reply, response, err := c.whole(ctx, p, payload, timeouts, fn)
	if err != nil {
		return nil, err
	}
	return c.reply(p, reply, response.Header, response.StatusCode)
}

// whole sends the request once and reads its whole answer within its time limit, telling fn of the answer as it opens: the completion the
// answer holds, and the answer, its body read and closed. A refusal, or an answer that is no completion, is the error
func (c *client) whole(ctx context.Context, p *prepared, payload []byte, timeouts transport.Timeouts, fn provider.StreamFunc) (map[string]any,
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
			return &transport.TimeoutError{Phase: transport.PhaseRead, Err: fmt.Errorf("The request took longer than its time limit of %s.", strs.Span(max(limit.Round(time.Second), time.Second)))}
		}
		return err
	}
	call = transport.Pin(call, p.call, p.spec, p.hosted)
	response, err := transport.Send(c.r.pool.Client(p.settings, connect, true), call, payload, false)
	if err != nil {
		return nil, nil, p.refused.Transport(ctx, transport.Timed(timedOut(err), transport.PhaseConnect))
	}
	defer response.Body.Close()
	opened(fn, response)
	reader, err := decoded(response)
	if err != nil {
		return nil, nil, p.refused.Transport(ctx, err)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, nil, p.refused.Transport(ctx, transport.Timed(timedOut(err), transport.PhaseRead))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, nil, p.refused.HTTP(response.StatusCode, data, response.Header)
	}
	var reply map[string]any
	if err := json.Unmarshal(data, &reply); err != nil {
		failure := p.refused.HTTP(response.StatusCode, data, response.Header)
		failure.Message = "Provider returned a non-JSON completion body: " + strings.TrimSpace(transport.FrameError(string(data), nil).Text)
		failure.Err = err
		return nil, nil, failure
	}
	return reply, response, nil
}

// HTTP request of the prepared body with its headers
func (c *client) request(ctx context.Context, p *prepared, payload []byte) (*http.Request, error) {
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	call.Header = p.header.Clone()
	if c.route.Sign != nil {
		if err := c.route.Sign(call, payload); err != nil {
			return nil, fmt.Errorf("The request to %s could not be signed: %w", c.route.Provider, err)
		}
	}
	return call, nil
}
