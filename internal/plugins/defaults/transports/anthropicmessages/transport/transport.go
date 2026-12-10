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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Carrier of the replies of this API in a stored message
const carrier = string(provider.ModeAnthropicMessages)

// Requests one call may send again after a refusal it can fix: the 1M beta dropped, refused thinking taken out, fast mode turned off
const recoveries = 3

// Rate limit headers that say a model has no fast mode capacity when they are 0
var fastLimits = []string{"anthropic-fast-input-tokens-limit", "anthropic-fast-output-tokens-limit"}

type registrant struct {
	config    *config.Config
	providers *provider.Registry
	models    *models.Models
	registry  *transport.Registry
	pool      transport.Pool
	claude    claudeCode
	rejected  *rejections
	// What endpoints showed, remembered from then on, by route: the 1M beta refused, tool input to be buffered, streaming refused
	drop1M, buffer, unstreamed sync.Map
}

func Register(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, m *models.Models) {
	registry.Register(&registrant{config: cfg, providers: providers, models: m, registry: registry,
		rejected: &rejections{dir: filepath.Join(cfg.Dir(), "cache"), sessions: map[string]map[string]bool{}}})
}

// Closes the connections the wire pools after a transient transport failure on a route of its API, so the route's next request dials anew.
// false when it held none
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

// Key of the route, which what its endpoint showed is remembered under
func (c *client) key() string {
	return c.route.Provider + "\x00" + c.route.Model + "\x00" + strings.TrimRight(c.route.BaseURL, "/")
}

func (c *client) buffered(p *prepared) bool {
	_, ok := c.r.buffer.Load(c.key())
	return ok
}

// Error of a request that asked for fast mode on a model with no fast capacity, sent again at standard speed
type slowError struct{ failure *provider.APIError }

func (e *slowError) Error() string { return e.failure.Error() }

func (e *slowError) Unwrap() error { return e.failure }

// The request as it is sent again at standard speed once the organization was found to have no fast mode capacity for its model, or the
// fast deployment of the model refused it: every field that asks for a tier left out, those nested in extra_body too, the usual deployment
// asked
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

// Streams one request, sent again where a refusal can be fixed. A request whose fast mode the organization has no capacity for goes again
// at standard speed, its answer saying so in Refused, so the caller stops asking for it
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
			transport.Say(fn, provider.EventStatus, "The provider turned down part of the request, so it is sent again with that part changed.")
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

// Takes every thinking block out of the prepared messages, for a request whose signatures were refused with none known to blame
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

// Whether a refused request is sent again, and whether its thinking all goes: the 1M beta a subscription can't use dropped, the refused
// thinking signatures remembered and taken out, fast mode turned off for a model without its capacity
func (c *client) recover(p *prepared, err error, fn provider.StreamFunc) (bool, bool) {
	if slow, ok := errors.AsType[*slowError](err); ok {
		if p.deployed {
			transport.Say(fn, provider.EventStatus, fmt.Sprintf("⚠ The fast deployment %v did not take the request (HTTP %d), so it goes to the "+
				"regular %s deployment at standard speed. Trying again.", p.body["model"], slow.failure.StatusCode, p.model))
			log.Warn().Err(slow.failure).Msgf("Fast mode: the fast %s deployment refused the request, so the regular deployment is used", p.model)
			return true, false
		}
		transport.Say(fn, provider.EventStatus, fmt.Sprintf("⚠ Your Anthropic organization can't use fast mode with %s, so this session uses "+
			"standard speed. Trying again.", p.model))
		log.Warn().Err(slow.failure).Msgf("Fast mode: %s has a fast-mode limit of 0; standard speed for this session", p.model)
		return true, false
	}
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok {
		return false, false
	}
	text := strings.ToLower(failure.Message)
	if failure.StatusCode == 400 && strings.Contains(text, "long context beta") && strings.Contains(text, "yet available") {
		if _, dropped := c.r.drop1M.LoadOrStore(c.key(), true); !dropped {
			log.Info().Msgf("Anthropic rejected the 1M context beta for %s; retrying without it for this client.", p.model)
			return true, false
		}
		return false, false
	}
	if signatureRefused(failure) {
		if len(p.thinking) == 0 {
			log.Warn().
				Msg("Anthropic refused a thinking signature the request carried none known of; sending it again without its thinking")
			return true, true
		}
		c.r.rejected.add(p.request.SessionID, p.thinking)
		log.Warn().Msgf("Anthropic refused %s; sending the request again without them for the rest of the session",
			strs.Count(len(p.thinking), "replayed thinking signature"))
		return true, false
	}
	return false, false
}

// One streamed attempt: the reply, whether any of it reached the user, and the error that ended it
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
		data, err := io.ReadAll(response.Body)
		if err != nil {
			return nil, false, p.refused.Transport(ctx, sent(err))
		}
		var message map[string]any
		if json.Unmarshal(data, &message) != nil {
			return nil, false, p.refused.Stream(transport.FrameError(string(data), response.Header))
		}
		if object, ok := message["error"]; ok && object != nil {
			return nil, false, p.refused.HTTP(response.StatusCode, data, response.Header)
		}
		log.Info().Msgf("Streaming request returned a final message object instead of an event stream; switching %s/%s to non-streaming "+
			"for this session.", c.route.Provider, c.route.Model)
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

// Error of a stream as its caller reads it: the consumer's own as it was, a provider's error in the stream as its refusal, a failure of
// the connection classified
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

// Error of a refused request, one that asked for fast mode on a model with no fast capacity told apart
func (c *client) refusal(p *prepared, response *http.Response, data []byte) error {
	failure := p.refused.HTTP(response.StatusCode, data, response.Header)
	// The fast deployment of the model is not there, takes no such request or has no room: it goes to the usual deployment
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

// One request that isn't streamed, waited on for its answer under the silent request limit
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

// opened tells the consumer of a request that the provider's answer arrived, with its headers, before its status is judged, so the rate
// limits a refusal states are kept as well
func opened(fn provider.StreamFunc, response *http.Response) {
	if fn != nil {
		_ = fn(provider.StreamEvent{Kind: provider.EventOpened, Header: response.Header})
	}
}

// inflate undoes the gzip a server put on its answer, which the HTTP client leaves in place when a header of the request asked for it, such
// as the Accept-Encoding the headers of a kind send. The body the caller closes stays the one the answer came with
func inflate(response *http.Response) error {
	if response.Uncompressed || !strings.EqualFold(strings.TrimSpace(response.Header.Get("Content-Encoding")), "gzip") {
		return nil
	}
	reader, err := gzip.NewReader(response.Body)
	if err != nil {
		return fmt.Errorf("The provider's answer says it is compressed, but it could not be read: %w", err)
	}
	response.Body = io.NopCloser(reader)
	return nil
}

// The request sent once and its whole answer read, within its time limit, its answer told to fn as it opens
func (c *client) once(ctx context.Context, p *prepared, address string, payload []byte, timeouts transport.Timeouts,
	fn provider.StreamFunc) (*provider.Response, error) {
	message, response, err := c.whole(ctx, p, address, payload, timeouts, fn)
	if err != nil {
		return nil, err
	}
	return c.normalize(p, message, response.Header, response.StatusCode)
}

// whole sends the request once and reads its whole answer within its time limit, telling fn of the answer as it opens: the message the
// answer holds, and the answer, its body read and closed. A refusal, or an answer that is no message, is the error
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
			return &transport.TimeoutError{Phase: transport.PhaseRead, Err: fmt.Errorf("The request took longer than its time limit of %s.", strs.Span(max(limit.Round(time.Second), time.Second)))}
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
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, nil, p.refused.Transport(ctx, transport.Timed(timedOut(err), transport.PhaseRead))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, nil, c.refusal(p, response, data)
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

// HTTP request of the body at the address with the prepared headers, signed when the route signs its requests. A route whose prompt cache
// keeps one server slot for each conversation is pinned to the slot of the request's own key. A request asked fresh carries the headers
// that keep it out of a response cache over every other header, so no added header puts it back in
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
			return nil, fmt.Errorf("The request to %s could not be signed: %w", c.route.Provider, err)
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

// Joins a fork's tag to the cache scope it came from, as transport.Forked writes the scope of a fork
const forkJoin = "::"

// slotKey returns the key a request pins a route's cache slot by: its affinity, which is the key of the work the context carries, else its
// cache scope. A fork's own scope goes over both, so a fork never takes the slot of the session it came from
func slotKey(call *provider.Call) string {
	if strings.Contains(call.Scope, forkJoin) {
		return call.Scope
	}
	return call.Affinity
}
