package transport

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials/aws"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// carrier is the message carrier key for Bedrock Converse.
const carrier = string(provider.ModeBedrockConverse)

// deniedNotice is emitted once when IAM denies streaming and the session falls back to non-streaming.
const deniedNotice = "⚠ AWS IAM denied streaming permissions. Falling back to non-streaming replies. Grant " +
	"bedrock:InvokeModelWithResponseStream in IAM to restore streaming."

// finishes maps Converse stop reasons to normalized finish reasons, built on first use.
var finishes = sync.OnceValue(func() map[string]string {
	return map[string]string{"end_turn": "stop", "stop_sequence": "stop", "tool_use": "tool_calls", "max_tokens": "length",
		"model_context_window_exceeded": "length", "content_filtered": "content_filter", "guardrail_intervened": "content_filter"}
})

type registrant struct {
	// Transport registry used for prompt caching policy.
	registry  *transport.Registry
	config    *config.Config
	providers *provider.Registry
	models    *models.Models
	pool      transport.Pool
	// Routes where IAM denied streaming.
	unstreamed sync.Map
}

func Register(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, m *models.Models) {
	registry.Register(&registrant{registry: registry, config: cfg, providers: providers, models: m})
}

func (r *registrant) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeBedrockConverse: func(route provider.Route) (provider.Client, error) {
			if strings.TrimSpace(route.BaseURL) == "" {
				return nil, fmt.Errorf("%s has no Bedrock endpoint URL for %s. Check the AWS region in /providers.", route.Provider, route.Model)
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

func (c *client) key() string {
	return c.route.Provider + "\x00" + c.route.Model + "\x00" + strings.TrimRight(c.route.BaseURL, "/")
}

// prepared stores a built Bedrock Converse request and its runtime metadata.
type prepared struct {
	request  *provider.Request
	call     *provider.Call
	spec     provider.Spec
	settings config.View
	model    string
	// Underlying foundation model ID resolved from an inference profile.
	foundation string
	// Prompt cache TTL (5m or 1h), or empty if caching is disabled.
	cache   string
	body    map[string]any
	tokens  int
	limits  transport.Limits
	refused transport.Refused
	aliases map[string]string
	// Parsed tool choice placed in toolConfig.
	chosen choice
	// Extra headers merged from the request and provider spec.
	headers map[string]string
	// Learned model capabilities and limits.
	knowledge *transport.Model
	// Expected request hops for output-budget scaling on non-streaming calls.
	hops int
}

// Rebuild resets pooled HTTP connections after a transient transport failure.
func (r *registrant) Rebuild(route provider.Route) bool {
	return r.pool.Reset()
}

// masked redacts secrets from reply text when configured.
func (p *prepared) masked(text string) string {
	if p.call == nil || p.call.Config == nil {
		return text
	}
	return terminal.RedactReply(p.call.Config, text)
}

// foundation returns the hook that finds the model serving the route's model: the route's own kind's, or else the one of the kind that
// claims the route's address.
func (c *client) foundation(spec provider.Spec) func(ctx context.Context, client *http.Client, route provider.Route, model string) string {
	if spec.Foundation != nil || c.r.models == nil {
		return spec.Foundation
	}
	if claimed := c.r.models.Kind(c.route.BaseURL); claimed != "" && claimed != spec.Name {
		if hosted, ok := c.r.providers.Spec(claimed); ok {
			return hosted.Foundation
		}
	}
	return nil
}

// kind returns the resolved provider spec for the route.
func (c *client) kind(cfg *config.Config) provider.Spec {
	if instance, ok := c.r.providers.Instance(cfg, c.route.Provider); ok && instance.ID == c.route.Provider && instance.Spec.Name == c.route.Spec {
		return instance.Spec
	}
	spec, _ := c.r.providers.RouteSpec(c.route)
	return spec
}

// prepare builds the request using known model facts (or fetches them if known is nil).
func (c *client) prepare(ctx context.Context, request *provider.Request, known *transport.Model) (*prepared, error) {
	return c.build(ctx, request, known, false)
}

// shape initializes prepared with provider metadata, inference-profile resolution, and provider.Call.
func (c *client) shape(ctx context.Context, request *provider.Request, known *transport.Model) *prepared {
	cfg := cmp.Or(request.Config, c.r.config)
	spec := c.kind(cfg)
	settings := cfg.View(providerconfig.Key).View(c.route.Provider)
	model := cmp.Or(strings.TrimSpace(request.Model), c.route.Model)
	if known == nil {
		known = transport.Know(ctx, c.r.models, cfg, c.route, model)
	}
	p := &prepared{request: request, spec: spec, settings: settings, model: model, knowledge: known}
	p.foundation = model
	if foundation := c.foundation(spec); foundation != nil {
		p.foundation = foundation(ctx, c.r.pool.Client(settings, transport.Seconds(30), true), c.route, model)
	}
	p.call = &provider.Call{Context: ctx, Route: c.route, Model: model, Settings: settings, Config: cfg, SessionID: request.SessionID, Source: request.Source,
		Scope: transport.Scope(request), Affinity: transport.Affinity(ctx, request), Ask: request.Reasoning.Ask(), UserTurn: request.UserTurn,
		Kind: c.r.providers.Spec, Facts: known.Facts, Fresh: request.Fresh, DataUse: request.DataUse}
	return p
}

// build constructs the Converse request body and headers, omitting tier fields when usual is true.
func (c *client) build(ctx context.Context, request *provider.Request, known *transport.Model, usual bool) (*prepared, error) {
	p := c.shape(ctx, request, known)
	cfg, spec, settings, model := p.call.Config, p.spec, p.settings, p.model
	known = p.knowledge
	// Determine cache TTL from settings and model facts, downgrading to 5m if 1h was previously refused.
	p.cache = c.r.registry.CacheTime(cfg, request, c.route)
	if _, refused := known.Facts.Remedy(transport.FieldCacheTTL); refused && p.cache != "" {
		p.cache = transportconfig.CacheShort
	}
	tools, aliases := transport.Reserved(request.Tools, spec.ReservedTools)
	p.aliases = aliases
	p.chosen = choiceOf(choiceAsked(request.Extra))
	p.body = c.body(p, tools)
	p.headers = map[string]string{}
	// Merge extra_body layers from spec, shape hooks, provider/model settings, and the request.
	budget := map[string]any{}
	if spec.ExtraBody != nil {
		added := spec.ExtraBody(p.call)
		maps.Copy(budget, added)
		layer(p.body, added, owned(p.chosen))
	}
	if spec.Shape != nil {
		extra, top := spec.Shape(p.call)
		maps.Copy(budget, extra)
		for _, fields := range []map[string]any{extra, top} {
			over(p.body, fields)
			maps.Copy(p.headers, headersOf(fields))
		}
	}
	// Layer provider/model settings over built fields and under request extras.
	provided := transport.ExtraBody(settings, model)
	maps.Copy(budget, provided)
	layer(p.body, provided, owned(p.chosen))
	over(p.body, request.Extra)
	maps.Copy(p.headers, headersOf(request.Extra))
	if nested, ok := request.Extra["extra_body"].(map[string]any); ok {
		maps.Copy(budget, nested)
	}
	p.hops = transport.OutputHops(budget)
	if tier := known.Facts.AskedTier(p.body); usual || tier != "" && known.Facts.TierRefused(provider.ModeBedrockConverse, tier) {
		p.body = known.Facts.WithoutTier(p.body)
	}
	p.body = known.Facts.ApplyRefused(p.body)
	p.tokens = known.Tokens(p.body)
	p.limits = transport.Limits{Config: cfg, Settings: settings, Model: model, Local: c.route.Local, Tokens: p.tokens, Deadline: request.Deadline,
		Floor: known.Floor()}
	p.refused = transport.Refused{Route: c.route, Model: model, Spec: spec, Kinds: c.r.providers, Classify: request.Classify, Sent: p.body,
		Known: known}
	return p, nil
}

// ownFields lists model-specific reasoning fields tracked under their own refusal paths.
var ownFields = []string{provider.FieldThinking, "output_config", fieldReasoningConfig}

// lifetimeNamed matches TTL-related validation errors, compiled on first use.
var lifetimeNamed = lazyRegexp(`(?i)\bttl\b`)

// asksLifetime reports whether any cachePoint in value specifies a ttl.
func asksLifetime(value any) bool {
	switch typed := value.(type) {
	case map[string]any:
		if point, ok := typed["cachePoint"].(map[string]any); ok {
			if _, asked := point["ttl"]; asked {
				return true
			}
		}
		for _, inner := range typed {
			if asksLifetime(inner) {
				return true
			}
		}
	case []any:
		for _, inner := range typed {
			if asksLifetime(inner) {
				return true
			}
		}
	}
	return false
}

// readConverse translates Converse-specific validation errors into transport lessons.
func readConverse(failure *provider.APIError, sent map[string]any, facts provider.Facts) []transport.Lesson {
	text := failure.Message + " " + fmt.Sprint(failure.Err)
	// Downgrade cachePoint TTL to 5m when the model accepts markers but rejects custom TTLs.
	if lifetimeNamed().MatchString(text) && asksLifetime(sent) {
		return []transport.Lesson{{Field: transport.FieldCacheTTL, Remedy: provider.UseValue(transportconfig.CacheShort)}}
	}
	if placement := refusedPlacement(text); placement != "" {
		return []transport.Lesson{{Field: markerField(placement), Remedy: provider.RemedyDrop}}
	}
	// Clear forced toolChoice when the model rejects toolConfig.toolChoice.
	config, _ := sent["toolConfig"].(map[string]any)
	if _, chose := config["toolChoice"]; chose && strings.Contains(strings.ToLower(text), "toolchoice") {
		return []transport.Lesson{{Field: fieldToolChoice, Remedy: provider.RemedyDrop}}
	}
	lessons := transport.Lessons(failure, sent, facts)
	for i, lesson := range lessons {
		own, ok := strings.CutPrefix(lesson.Field, "additionalModelRequestFields.")
		if !ok {
			continue
		}
		for _, field := range ownFields {
			if own == field || strings.HasPrefix(own, field+".") {
				lessons[i].Field = own
			}
		}
	}
	return lessons
}

func (c *client) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	cfg := cmp.Or(request.Config, c.r.config)
	known := transport.Know(ctx, c.r.models, cfg, c.route, cmp.Or(strings.TrimSpace(request.Model), c.route.Model))
	p, err := c.prepare(ctx, request, known)
	if err != nil {
		return nil, err
	}
	resent := map[string]bool{}
	// Handle flex-tier delays or fallback to standard tier.
	var slower transport.Slower
	for {
		var response *provider.Response
		delivered := false
		if _, off := c.r.unstreamed.Load(c.key()); off {
			response, err = c.complete(ctx, p, fn)
		} else {
			response, delivered, err = c.stream(ctx, p, fn)
		}
		if err == nil && response != nil && slower.Refused() {
			response.Refused = "flex"
		}
		if err == nil && response != nil {
			known.Answered(response.Usage)
		}
		if err == nil || delivered || ctx.Err() != nil {
			return response, err
		}
		// Read tier from the built body, which includes provider-added settings.
		view := *request
		view.Extra = p.body
		again, stopped := slower.Again(ctx, err, &view, "Amazon Bedrock", known, fn)
		if stopped != nil {
			return nil, stopped
		}
		if again != nil {
			if slower.Refused() {
				usual := *request
				usual.Extra = known.Facts.WithoutTier(request.Extra)
				request = &usual
			}
			if p, err = c.build(ctx, request, known, slower.Refused()); err != nil {
				return nil, err
			}
			continue
		}
		failure, _ := errors.AsType[*provider.APIError](err)
		text := ""
		if failure != nil {
			text = failure.Message + " " + fmt.Sprint(failure.Err)
		}
		if known.Taught(err, p.body, readConverse) {
			transport.Say(fn, provider.EventStatus, "The provider rejected part of the request. Retrying with an adjusted payload.")
			if p, err = c.build(ctx, request, known, slower.Refused()); err != nil {
				return nil, err
			}
			continue
		}
		if redactedRefusal().MatchString(text) && !resent["redacted"] {
			if body, changed := stripRedacted(p.body); changed {
				resent["redacted"] = true
				log.Warn().Str("model", p.model).Msg("Provider rejected replayed redacted reasoning, retrying without it")
				p.body = body
				continue
			}
		}
		if _, off := c.r.unstreamed.Load(c.key()); !off && denied(text) {
			c.r.unstreamed.Store(c.key(), true)
			log.Info().Msg("bedrock: converse_stream denied by IAM, using non-streaming converse() for this session.")
			transport.Say(fn, provider.EventStatus, deniedNotice)
			continue
		}
		return nil, err
	}
}

// denied reports whether an error indicates IAM denied InvokeModelWithResponseStream.
func denied(text string) bool {
	lower := strings.ToLower(text)
	if !strings.Contains(lower, "invokemodelwithresponsestream") {
		return false
	}
	for _, phrase := range []string{"accessdeniedexception", "unauthorizedexception", "not authorized", "accessdenied"} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// request marshals the body and builds a signed HTTP POST request for operation.
func (c *client) request(ctx context.Context, p *prepared, operation string) (*http.Request, []byte, error) {
	payload, err := json.Marshal(p.body)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed to marshal Bedrock request: %w", err)
	}
	header, err := c.header(p)
	if err != nil {
		return nil, nil, err
	}
	return c.signed(ctx, strings.TrimRight(c.route.BaseURL, "/")+aws.ModelPath(p.model, operation), header, payload)
}

// header builds non-auth request headers from route, spec, and extra config.
func (c *client) header(p *prepared) (http.Header, error) {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("User-Agent", provider.UserAgent("IcebathAgent"))
	for name, value := range c.route.Headers {
		h.Set(name, value)
	}
	if p.spec.RequestHeaders != nil {
		for name, value := range p.spec.RequestHeaders(p.call) {
			h.Set(name, value)
		}
	}
	for name, value := range p.headers {
		h.Set(name, value)
	}
	if err := transport.Extra(h, p.call.Config, p.spec, c.route, p.settings, p.call.Affinity, false); err != nil {
		return nil, err
	}
	return h, nil
}

// signed creates a POST request and signs it or applies the route's API key.
func (c *client) signed(ctx context.Context, address string, header http.Header, payload []byte) (*http.Request, []byte, error) {
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	call.Header = header
	if c.route.Sign != nil {
		if err := c.route.Sign(call, payload); err != nil {
			return nil, nil, fmt.Errorf("Failed to sign request for %s: %w", c.route.Provider, err)
		}
	} else {
		c.route.KeyForm().Set(call.Header, c.route.APIKey)
	}
	return call, payload, nil
}

// refusal parses an AWS error response into a normalized APIError.
func refusal(p *prepared, response *http.Response, data []byte) *provider.APIError {
	code, message := aws.ErrorOf(response.Header, response.StatusCode, data)
	body, _ := json.Marshal(transport.ErrorBody(map[string]any{"code": code, "message": cmp.Or(message, string(data))}, response.StatusCode))
	failure := p.refused.HTTP(response.StatusCode, body, response.Header)
	if message != "" && !strings.Contains(failure.Message, code) {
		failure.Message = code + ": " + failure.Message
	}
	return failure
}

// stream executes a single streaming ConverseStream attempt.
func (c *client) stream(ctx context.Context, p *prepared, fn provider.StreamFunc) (*provider.Response, bool, error) {
	timeouts := p.limits.Stream(ctx)
	if p.call.Facts.AskedTier(p.body) == "flex" {
		timeouts = timeouts.Flex()
	}
	tell := &told{fn: fn}
	defer tell.end()
	watch := &transport.Watch{Timeouts: timeouts, Model: p.model, Tokens: p.tokens, Emit: tell.stream(), Known: p.knowledge}
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	call, payload, err := c.request(attempt, p, "converse-stream")
	if err != nil {
		return nil, false, err
	}
	call = transport.Pin(call, p.call, p.spec)
	stop := watch.Headers(cancel)
	response, err := transport.Send(c.r.pool.Client(p.settings, timeouts.Connect, false), call, payload, true)
	stop()
	sent := func(err error) error {
		return &transport.SentError{URL: call.URL.String(), Bytes: len(payload), Err: err}
	}
	if err != nil {
		return nil, false, p.refused.Transport(ctx, sent(watch.Failed(ctx, err)))
	}
	defer response.Body.Close()
	if err := tell.opened(response.Header); err != nil {
		return nil, false, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
		return nil, false, refusal(p, response, data)
	}
	s := newStream(p, tell.stream(), response.Header)
	events := transport.NewEventStream(response.Body)
	next := func() (*transport.Frame, error) {
		for {
			m, err := events.Next()
			if err != nil {
				return nil, err
			}
			if failure := m.Exception(response.Header); failure != nil {
				return nil, failure
			}
			if event := m.Header(":event-type"); event != "" {
				return &transport.Frame{Event: event, Data: string(m.Payload), Fields: map[string]string{}}, nil
			}
		}
	}
	if err := watch.Run(ctx, next, s.frame); err != nil {
		if stop, ok := errors.AsType[*stopped](err); ok {
			return nil, s.delivered, stop.err
		}
		if failure, ok := errors.AsType[*transport.StreamError](err); ok {
			return nil, s.delivered, p.refused.Stream(failure)
		}
		if _, ok := errors.AsType[*provider.APIError](err); ok {
			return nil, s.delivered, err
		}
		return nil, s.delivered, p.refused.Transport(ctx, sent(err))
	}
	if !s.stopped {
		return nil, s.delivered, p.refused.Closed()
	}
	if err := s.finalizeTools(); err != nil {
		if failure, ok := errors.AsType[*transport.StreamError](err); ok {
			return nil, s.delivered, p.refused.Stream(failure)
		}
		return nil, s.delivered, err
	}
	reply := s.parts.build(p, s.ordered(), s.usage, s.reason)
	if len(s.dropped) > 0 {
		reply.Cut = &provider.Cut{Dropped: s.dropped}
	}
	identify(p, reply, response.Header, response.StatusCode, s.metadata)
	return reply, s.delivered, nil
}

// requestIDHeader is the HTTP header containing the AWS request ID.
const requestIDHeader = "x-amzn-RequestId"

// identify populates response headers, AWS request ID, upstream metadata, and served model ID.
func identify(p *prepared, reply *provider.Response, header http.Header, status int, answer map[string]any) {
	reply.Header = header
	reply.ID = strings.TrimSpace(header.Get(requestIDHeader))
	reply.Upstream = transport.Upstream(answer)
	reply.Model = transport.Served(header, status, p.foundation, p.spec.ServedHeaders)
}

// complete runs a non-streaming Converse call under quiet-request timeouts.
func (c *client) complete(ctx context.Context, p *prepared, fn provider.StreamFunc) (*provider.Response, error) {
	timeouts, quiet := p.limits.Stream(ctx), p.limits.Quiet(ctx, p.call.Ask.Requested(), p.hops)
	if p.call.Facts.AskedTier(p.body) == "flex" {
		timeouts, quiet = timeouts.Flex(), quiet.Flex()
	}
	// Synchronize callbacks between transport.Await and the HTTP call goroutine.
	tell := &told{fn: fn}
	watch := &transport.Watch{Timeouts: quiet, Model: p.model, Tokens: p.tokens, Emit: tell.stream(), Known: p.knowledge}
	response, err := transport.Await(ctx, watch, func(ctx context.Context) (*provider.Response, error) {
		bounded, cancel := context.WithTimeout(ctx, timeouts.Request)
		defer cancel()
		call, payload, err := c.request(bounded, p, "converse")
		if err != nil {
			return nil, err
		}
		call = transport.Pin(call, p.call, p.spec)
		response, err := transport.Send(c.r.pool.Client(p.settings, timeouts.Connect, false), call, payload, false)
		if err != nil {
			return nil, p.refused.Transport(ctx, transport.Timed(err, transport.PhaseConnect))
		}
		defer response.Body.Close()
		if err := tell.opened(response.Header); err != nil {
			return nil, err
		}
		return c.whole(ctx, p, response)
	})
	tell.end()
	if err != nil {
		return nil, err
	}
	return response, transport.Replay(response, fn)
}

// whole reads and normalizes a non-streaming Converse response.
func (c *client) whole(ctx context.Context, p *prepared, response *http.Response) (*provider.Response, error) {
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
		return nil, refusal(p, response, data)
	}
	data, err := transport.ReadReply(response.Body, response.Header)
	if err != nil {
		if stream, ok := errors.AsType[*transport.StreamError](err); ok {
			return nil, p.refused.Stream(stream)
		}
		return nil, p.refused.Transport(ctx, transport.Timed(err, transport.PhaseRead))
	}
	answer, ok := decoded(data)
	if !ok {
		return nil, p.refused.Stream(transport.FrameError(string(data), response.Header))
	}
	if _, ok := answer["output"]; !ok {
		return nil, p.refused.Empty("Bedrock returned an empty reply. Resend your message.", nil)
	}
	reply := c.normalize(p, answer)
	identify(p, reply, response.Header, response.StatusCode, answer)
	return reply, nil
}

// normalize converts a complete Converse response into a provider.Response.
func (c *client) normalize(p *prepared, answer map[string]any) *provider.Response {
	parts := &parts{}
	var ordered []any
	output, _ := answer["output"].(map[string]any)
	message, _ := output["message"].(map[string]any)
	content, _ := message["content"].([]any)
	for _, item := range content {
		b, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch {
		case b["text"] != nil:
			piece := fmt.Sprint(b["text"])
			parts.texts = append(parts.texts, piece)
			ordered = append(ordered, map[string]any{"text": piece})
		case b["reasoningContent"] != nil:
			kept := map[string]any{}
			parts.reasoning(b["reasoningContent"], kept)
			if len(kept) > 0 {
				ordered = append(ordered, map[string]any{"reasoningContent": kept})
			}
		case b["toolUse"] != nil:
			tu, _ := b["toolUse"].(map[string]any)
			input := tu["input"]
			if input == nil {
				input = map[string]any{}
			}
			ordered = append(ordered, toolUse(transport.Text(tu["toolUseId"]), transport.Text(tu["name"]), input))
			parts.call(transport.Text(tu["toolUseId"]), transport.Text(tu["name"]), input)
		}
	}
	usage, _ := answer["usage"].(map[string]any)
	if tier := tierOf(answer); tier != "" && usage != nil {
		usage["serviceTier"] = tier
	}
	return parts.build(p, ordered, usage, cmp.Or(transport.Text(answer["stopReason"]), "end_turn"))
}

// parts accumulates text, tool calls, and redacted reasoning from a response.
type parts struct {
	texts []string
	calls []*sessionsv1.ToolCall
	// Base64-encoded redacted reasoning entries.
	redacted []any
}

func (r *parts) call(id, name string, input any) {
	args, err := json.Marshal(input)
	if err != nil {
		args = []byte("{}")
	}
	r.calls = append(r.calls, &sessionsv1.ToolCall{Id: id, Name: name, Arguments: string(args)})
}

// reasoning merges a reasoningContent payload into kept and returns any added text.
func (r *parts) reasoning(raw any, kept map[string]any) string {
	reasoning, ok := raw.(map[string]any)
	if !ok {
		return ""
	}
	if nested, ok := reasoning["reasoningText"].(map[string]any); ok {
		reasoning = maps.Clone(reasoning)
		maps.Copy(reasoning, nested)
	}
	piece := transport.Text(reasoning["text"])
	if piece != "" {
		kept["text"] = transport.Text(kept["text"]) + piece
	}
	if signature := transport.Text(reasoning["signature"]); signature != "" {
		kept["signature"] = transport.Text(kept["signature"]) + signature
	}
	if data := transport.Text(reasoning["redactedContent"]); data != "" {
		r.redacted = append(r.redacted, map[string]any{"type": "redacted_thinking", "data": data})
		kept["redactedContentBase64"] = data
	}
	return piece
}

// build assembles the final provider.Response, masking secrets in unsigned reasoning while keeping signed and redacted blocks intact.
func (r *parts) build(p *prepared, ordered []any, usage map[string]any, stop string) *provider.Response {
	var details []any
	var thoughts []string
	kept := make([]any, 0, len(ordered))
	for _, item := range ordered {
		b, _ := item.(map[string]any)
		reasoning, ok := b["reasoningContent"].(map[string]any)
		if !ok {
			kept = append(kept, item)
			continue
		}
		signature := transport.Text(reasoning["signature"])
		if piece := transport.Text(reasoning["text"]); piece != "" {
			thoughts = append(thoughts, piece)
			detail := map[string]any{"type": "thinking", "thinking": piece}
			if signature != "" {
				detail["signature"] = signature
			} else if masked := p.masked(piece); masked != piece {
				detail["thinking"] = masked
				reasoning = maps.Clone(reasoning)
				reasoning["text"] = masked
				block := maps.Clone(b)
				block["reasoningContent"] = reasoning
				item = block
			}
			details = append(details, detail)
		}
		kept = append(kept, item)
		if data := transport.Text(reasoning["redactedContentBase64"]); data != "" {
			details = append(details, map[string]any{"type": "redacted_thinking", "data": data})
		}
	}
	if len(details) == 0 {
		details = r.redacted
	}
	if len(details) > 0 {
		details = append(details, map[string]any{"type": issuerRecord, "provider": p.call.Route.Provider, "model": p.foundation})
	}
	finish, ok := finishes()[stop]
	if !ok {
		finish = "stop"
	}
	if len(r.calls) > 0 && finish == "stop" {
		finish = "tool_calls"
	}
	for _, call := range r.calls {
		if original, ok := p.aliases[call.Name]; ok {
			call.Name = original
		}
	}
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: strings.Join(r.texts, "\n"), Reasoning: strings.Join(thoughts, "\n\n"),
		ToolCalls: r.calls, FinishReason: finish}
	if len(details) > 0 || len(kept) > 0 {
		if raw, err := json.Marshal(carried{Details: details, Blocks: kept}); err == nil {
			message.Carriers = map[string][]byte{carrier: raw}
		}
	}
	count := func(key string) int64 { return tokens(usage[key]) }
	reply := &provider.Response{Message: message, FinishReason: finish}
	if len(usage) > 0 {
		writes, split := lifetimes(usage["cacheDetails"])
		// Prefer the tier reported in the response over the requested tier.
		reply.Usage = &provider.Usage{Input: count("inputTokens"), CacheRead: count("cacheReadInputTokens"),
			CacheWrite: max(count("cacheWriteInputTokens"), split), Output: count("outputTokens"),
			Tier: cmp.Or(transport.Text(usage["serviceTier"]), p.call.Facts.AskedTier(p.body)), Writes: writes}
	}
	return reply
}

// lifetimes extracts per-TTL cache write counts and their total from cacheDetails.
func lifetimes(details any) (provider.Writes, int64) {
	var writes provider.Writes
	total := int64(0)
	list, _ := details.([]any)
	for _, item := range list {
		detail, _ := item.(map[string]any)
		lifetime := strings.ToLower(strings.TrimSpace(transport.Text(detail["ttl"])))
		if i := slices.Index(provider.WriteTiers[:], lifetime); i >= 0 {
			n := tokens(detail["inputTokens"])
			writes[i] += n
			total += n
		}
	}
	return writes, total
}

// tierOf extracts the service tier string from a Converse response or stream metadata.
func tierOf(answer map[string]any) string {
	shape, _ := answer["serviceTier"].(map[string]any)
	return strings.ToLower(strings.TrimSpace(transport.Text(shape["type"])))
}

// bedrockToolBlock buffers streamed JSON input for one ConverseStream toolUse content block.
type bedrockToolBlock struct {
	index int
	id    string
	name  string
	input strings.Builder
}

// stream tracks state for an active ConverseStream response.
type stream struct {
	p      *prepared
	fn     provider.StreamFunc
	header http.Header
	parts  *parts
	blocks map[int]map[string]any
	// Active block index when a delta omits contentBlockIndex.
	current   int
	open      bool
	tools     map[int]*bedrockToolBlock
	doneTools []*bedrockToolBlock
	// Tool names truncated by the output limit, populated by finalizeTools.
	dropped []string
	text    []string
	// Suppress streaming text deltas once a tool call begins.
	calling   bool
	stopped   bool
	reason    string
	usage     map[string]any
	delivered bool
	// Full metadata event including router fields.
	metadata map[string]any
}

func newStream(p *prepared, fn provider.StreamFunc, header http.Header) *stream {
	return &stream{p: p, fn: fn, header: header, parts: &parts{}, blocks: map[int]map[string]any{}, tools: map[int]*bedrockToolBlock{}}
}

// stopped wraps an error returned by the stream consumer.
type stopped struct{ err error }

func (e *stopped) Error() string { return e.err.Error() }

func (e *stopped) Unwrap() error { return e.err }

func (s *stream) emit(kind provider.EventKind, text string) error {
	if s.fn == nil {
		return nil
	}
	if err := s.fn(provider.StreamEvent{Kind: kind, Text: text}); err != nil {
		return &stopped{err}
	}
	return nil
}

// index returns the content block index for an event.
func (s *stream) index(payload map[string]any, start bool) int {
	if n, ok := payload["contentBlockIndex"].(float64); ok {
		return int(n)
	}
	if start || !s.open {
		return len(s.blocks)
	}
	return s.current
}

func (s *stream) flush() {
	if len(s.text) > 0 {
		s.parts.texts = append(s.parts.texts, strings.Join(s.text, ""))
		s.text = nil
	}
}

// frame processes a single Bedrock event-stream frame.
func (s *stream) frame(f *transport.Frame) (bool, bool, error) {
	var payload map[string]any
	if json.Unmarshal([]byte(f.Data), &payload) != nil {
		return false, false, transport.FrameError(f.Data, s.header)
	}
	if err := s.emit(provider.EventActivity, "receiving the reply"); err != nil {
		return true, true, err
	}
	switch f.Event {
	case "contentBlockStart":
		i := s.index(payload, true)
		s.current, s.open = i, true
		start, _ := payload["start"].(map[string]any)
		if tu, ok := start["toolUse"].(map[string]any); ok {
			s.calling = true
			s.flush()
			id, name := transport.Text(tu["toolUseId"]), transport.Text(tu["name"])
			s.tools[i] = &bedrockToolBlock{index: i, id: id, name: name}
			s.blocks[i] = toolUse(id, name, map[string]any{})
			shown := name
			if original, ok := s.p.aliases[shown]; ok {
				shown = original
			}
			if err := s.emit(provider.EventToolStart, shown); err != nil {
				return true, true, err
			}
		}
	case "contentBlockDelta":
		i := s.index(payload, false)
		s.current, s.open = i, true
		delta, _ := payload["delta"].(map[string]any)
		switch {
		case delta["text"] != nil:
			piece := fmt.Sprint(delta["text"])
			b := s.blocks[i]
			if b == nil {
				b = map[string]any{"text": ""}
				s.blocks[i] = b
			}
			b["text"] = transport.Text(b["text"]) + piece
			s.text = append(s.text, piece)
			if !s.calling && piece != "" {
				s.delivered = true
				if err := s.emit(provider.EventTextDelta, piece); err != nil {
					return true, true, err
				}
			}
		case delta["toolUse"] != nil:
			if tb := s.tools[i]; tb != nil {
				tu, _ := delta["toolUse"].(map[string]any)
				piece := transport.Text(tu["input"])
				if tb.input.Len()+len(piece) > transport.FrameLimit {
					const msg = "The provider sent tool arguments larger than 64 MB, so the reply was stopped."
					return true, true, &transport.StreamError{Body: transport.ErrorBody(map[string]any{"message": msg}, 0), Text: msg, Header: s.header}
				}
				tb.input.WriteString(piece)
			}
		case delta["reasoningContent"] != nil:
			b := s.blocks[i]
			if b == nil {
				b = map[string]any{"reasoningContent": map[string]any{}}
				s.blocks[i] = b
			}
			kept, _ := b["reasoningContent"].(map[string]any)
			if piece := s.parts.reasoning(delta["reasoningContent"], kept); piece != "" {
				s.delivered = true
				if err := s.emit(provider.EventReasoningDelta, piece); err != nil {
					return true, true, err
				}
			}
		}
	case "contentBlockStop":
		i := s.index(payload, false)
		s.open = false
		if tb, ok := s.tools[i]; ok {
			delete(s.tools, i)
			s.doneTools = append(s.doneTools, tb)
		} else {
			s.flush()
		}
	case "messageStop":
		s.stopped = true
		s.reason = cmp.Or(transport.Text(payload["stopReason"]), "end_turn")
	case "metadata":
		s.metadata = payload
		usage, _ := payload["usage"].(map[string]any)
		s.usage = map[string]any{}
		for _, k := range []string{"inputTokens", "outputTokens", "cacheReadInputTokens", "cacheWriteInputTokens", "cacheDetails"} {
			s.usage[k] = usage[k]
		}
		if tier := tierOf(payload); tier != "" {
			s.usage["serviceTier"] = tier
		}
	}
	return true, false, nil
}

// finalizeTools validates or repairs streamed toolUse JSON inputs after messageStop sets the stop reason. Replies that hit the
// output limit preserve every toolUse block (repairing incomplete or invalid JSON when possible, falling back to empty JSON) and
// record truncated blocks in dropped. Any other reply with an unclosed or invalid tool block fails as a broken stream.
func (s *stream) finalizeTools() error {
	truncated := finishes()[s.reason] == "length"
	open := slices.Sorted(maps.Keys(s.tools))
	if len(open) > 0 && !truncated {
		return transport.FrameError(s.tools[open[0]].input.String(), s.header)
	}
	pending := slices.Clone(s.doneTools)
	for _, i := range open {
		pending = append(pending, s.tools[i])
	}
	slices.SortStableFunc(pending, func(a, b *bedrockToolBlock) int { return cmp.Compare(a.index, b.index) })
	// Blocks are written in order, so the output limit can only have cut the last one.
	last := -1
	for i := range s.blocks {
		last = max(last, i)
	}
	s.dropped = nil
	for _, tb := range pending {
		raw := tb.input.String()
		var input any = map[string]any{}
		cut := s.tools[tb.index] == tb
		if strings.TrimSpace(raw) != "" && !exact([]byte(raw), &input) {
			if repaired := transport.RepairArguments(raw, tb.name); repaired == "{}" || !exact([]byte(repaired), &input) {
				if !truncated {
					return transport.FrameError(raw, s.header)
				}
				input = map[string]any{}
			}
			cut = cut || truncated
		}
		if cut && tb.index == last {
			name := tb.name
			if original, ok := s.p.aliases[name]; ok {
				name = original
			}
			s.dropped = append(s.dropped, name)
		}
		s.parts.call(tb.id, tb.name, input)
		if b, ok := s.blocks[tb.index]; ok {
			if tu, ok := b["toolUse"].(map[string]any); ok {
				tu["input"] = input
			}
		}
	}
	return nil
}

// ordered flushes pending text and returns content blocks in block index order.
func (s *stream) ordered() []any {
	s.flush()
	indexes := slices.Sorted(maps.Keys(s.blocks))
	out := make([]any, 0, len(indexes))
	for _, i := range indexes {
		if b := s.blocks[i]; len(b) > 0 {
			if reasoning, ok := b["reasoningContent"].(map[string]any); ok && len(reasoning) == 0 {
				continue
			}
			out = append(out, b)
		}
	}
	return out
}

// choiceAsked returns the top-level or nested extra_body tool_choice.
func choiceAsked(extra map[string]any) any {
	if value, ok := extra["tool_choice"]; ok {
		return value
	}
	if nested, ok := extra["extra_body"].(map[string]any); ok {
		return choiceAsked(nested)
	}
	return nil
}

// owned marks toolConfig fields managed by the transport's tool choice.
func owned(chosen choice) map[string]any {
	switch chosen.kind {
	case "":
		return nil
	case "none":
		return map[string]any{"toolConfig": true}
	}
	return map[string]any{"toolConfig": map[string]any{"toolChoice": true}}
}

// over applies extra fields onto body, skipping tool_choice and extra_headers.
func over(body, extra map[string]any) {
	if nested, ok := extra["extra_body"].(map[string]any); ok {
		over(body, nested)
	}
	for key, value := range extra {
		switch key {
		case "extra_body", "extra_headers", "tool_choice":
		default:
			body[key] = cloned(value)
		}
	}
}

// headersOf extracts extra_headers from top-level and nested extra_body maps.
func headersOf(extra map[string]any) map[string]string {
	headers := map[string]string{}
	if nested, ok := extra["extra_body"].(map[string]any); ok {
		maps.Copy(headers, headersOf(nested))
	}
	switch table := extra["extra_headers"].(type) {
	case map[string]string:
		maps.Copy(headers, table)
	case map[string]any:
		for name, value := range table {
			if value != nil {
				headers[name] = fmt.Sprint(value)
			}
		}
	}
	return headers
}

// layer merges provider fields into body while preserving fields marked in own.
func layer(body, fields, own map[string]any) {
	for key, value := range fields {
		mine, kept := own[key]
		inner, nested := mine.(map[string]any)
		if kept && !nested {
			continue
		}
		if object, ok := value.(map[string]any); ok {
			if held, holds := body[key].(map[string]any); holds || nested {
				target := maps.Clone(held)
				if target == nil {
					target = map[string]any{}
				}
				layer(target, object, inner)
				if holds || len(target) > 0 {
					body[key] = target
				}
				continue
			}
		} else if nested {
			continue
		}
		if list, ok := value.([]any); ok {
			if held, holds := body[key].([]any); holds {
				body[key] = joined(held, list)
				continue
			}
		}
		body[key] = cloned(value)
	}
}

// joined appends unique entries from list onto held.
func joined(held, list []any) []any {
	out := slices.Clone(held)
	for _, entry := range list {
		if !slices.ContainsFunc(out, func(have any) bool { return reflect.DeepEqual(have, entry) }) {
			out = append(out, cloned(entry))
		}
	}
	return out
}

// cloned deep-copies maps and slices to prevent mutating config or request inputs.
func cloned(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, inner := range typed {
			out[key] = cloned(inner)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, inner := range typed {
			out[i] = cloned(inner)
		}
		return out
	}
	return value
}

// told serializes StreamEvent callbacks across goroutines and stops emitting after end.
type told struct {
	mu    sync.Mutex
	fn    provider.StreamFunc
	ended bool
}

// stream returns the synchronized StreamFunc or nil if unset.
func (t *told) stream() provider.StreamFunc {
	if t.fn == nil {
		return nil
	}
	return t.event
}

func (t *told) event(event provider.StreamEvent) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended {
		return nil
	}
	return t.fn(event)
}

// opened emits EventOpened with the response headers.
func (t *told) opened(header http.Header) error {
	if t.fn == nil {
		return nil
	}
	return t.event(provider.StreamEvent{Kind: provider.EventOpened, Header: header})
}

func (t *told) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ended = true
}
