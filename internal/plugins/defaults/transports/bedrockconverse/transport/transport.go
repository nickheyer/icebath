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
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials/aws"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/transport"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Carrier of the replies of this API in a stored message
const carrier = string(provider.ModeBedrockConverse)

// Line shown once IAM refuses ConverseStream and the session goes on without streaming
const deniedNotice = "⚠ AWS does not allow these credentials to stream replies, so replies come whole instead. Grant " +
	"bedrock:InvokeModelWithResponseStream in AWS IAM to stream them again."

// Stop reasons as finish reasons
var finishes = map[string]string{"end_turn": "stop", "stop_sequence": "stop", "tool_use": "tool_calls", "max_tokens": "length",
	"content_filtered": "content_filter", "guardrail_intervened": "content_filter"}

type registrant struct {
	// Registry the wire registers into, which says how long a request's prompt is cached
	registry  *transport.Registry
	config    *config.Config
	providers *provider.Registry
	models    *models.Models
	pool      transport.Pool
	profiles  aws.Profiles
	// Routes IAM refused streaming to
	unstreamed sync.Map
}

func Register(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, m *models.Models) {
	registry.Register(&registrant{registry: registry, config: cfg, providers: providers, models: m})
}

func (r *registrant) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeBedrockConverse: func(route provider.Route) (provider.Client, error) {
			if strings.TrimSpace(route.BaseURL) == "" {
				return nil, fmt.Errorf("%s has no Bedrock address for %s. Check the AWS region in /providers.", route.Provider, route.Model)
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

// One request shaped for Converse
type prepared struct {
	request  *provider.Request
	call     *provider.Call
	spec     provider.Spec
	settings config.View
	model    string
	// Model the request is served by, an application inference profile's own
	foundation string
	// How long the request's prompt is cached, 5m or 1h, empty when nothing of it is
	cache   string
	body    map[string]any
	tokens  int
	limits  transport.Limits
	refused transport.Refused
	aliases map[string]string
	// Tool choice the request's fields ask, which goes in the toolConfig
	chosen choice
	// Headers the request's fields and its kind add, such as those a service tier is asked with
	headers map[string]string
	// What is known of the model, and where the request's replies and refusals teach about it
	knowledge *transport.Model
	// Requests the provider may spread the output budget of the request's extra_body over, which the wait of a request that isn't streamed
	// is scaled by
	hops int
}

// Rebuild closes the connections the wire pools after a transient transport failure, so the route's next request dials anew. false when it
// held none
func (r *registrant) Rebuild(route provider.Route) bool {
	return r.pool.Reset()
}

// masked returns text of the reply as the session keeps it, with the profile's secrets masked
func (p *prepared) masked(text string) string {
	if p.call == nil || p.call.Config == nil {
		return text
	}
	return terminal.RedactReply(p.call.Config, text)
}

// Kind of the route as its provider has it, otherwise as its plugin registers it
func (c *client) kind(cfg *config.Config) provider.Spec {
	if instance, ok := c.r.providers.Instance(cfg, c.route.Provider); ok && instance.ID == c.route.Provider && instance.Spec.Name == c.route.Spec {
		return instance.Spec
	}
	spec, _ := c.r.providers.RouteSpec(c.route)
	return spec
}

// prepare builds the request from what is known of its model: known when it is built again after a refusal taught something, otherwise
// what the models host knows now.
func (c *client) prepare(ctx context.Context, request *provider.Request, known *transport.Model) (*prepared, error) {
	return c.build(ctx, request, known, false)
}

// shape returns the request with what its body is built from: the route's kind, the provider's settings, the facts known about its model,
// the model an application inference profile serves and the call the kind hooks receive. known is nil to read the current facts from the
// models host
func (c *client) shape(ctx context.Context, request *provider.Request, known *transport.Model) *prepared {
	cfg := cmp.Or(request.Config, c.r.config)
	spec := c.kind(cfg)
	settings := cfg.View(providerconfig.Key).View(c.route.Provider)
	model := cmp.Or(strings.TrimSpace(request.Model), c.route.Model)
	if known == nil {
		known = transport.Know(ctx, c.r.models, cfg, c.route, model)
	}
	p := &prepared{request: request, spec: spec, settings: settings, model: model, knowledge: known}
	region := cmp.Or(c.route.Region, aws.EndpointRegion(c.route.BaseURL))
	bearer := ""
	if c.route.Sign == nil {
		bearer = strings.TrimSpace(c.route.APIKey)
	}
	var control func(region string) (string, error)
	if c.route.Endpoint != nil {
		control = func(region string) (string, error) { return c.route.Endpoint(aws.BedrockControl.ID, region) }
	}
	p.foundation = c.r.profiles.Resolve(ctx, c.r.pool.Client(settings, transport.Seconds(30), true), model, cmp.Or(region, "us-east-1"),
		control, c.route.Sign, bearer)
	p.call = &provider.Call{Context: ctx, Route: c.route, Model: model, Settings: settings, Config: cfg, SessionID: request.SessionID, Source: request.Source,
		Scope: transport.Scope(request), Affinity: transport.Affinity(ctx, request), Ask: request.Reasoning.Ask(), UserTurn: request.UserTurn,
		Kind: c.r.providers.Spec, Facts: known.Facts, Fresh: request.Fresh, DataUse: request.DataUse}
	return p
}

// build shapes the request as prepare does. A request sent again at the usual tier passes usual, and then none of its fields asks for a
// tier, neither its own nor those the provider's settings add
func (c *client) build(ctx context.Context, request *provider.Request, known *transport.Model, usual bool) (*prepared, error) {
	p := c.shape(ctx, request, known)
	cfg, spec, settings, model := p.call.Config, p.spec, p.settings, p.model
	known = p.knowledge
	// The prompt is cached as long as the cache duration setting, the automatic tier and the route's ceiling say, every value of the setting
	// that turns caching off leaving it uncached, and for the shorter time once the provider refused the longer lifetime for the model
	p.cache = c.r.registry.CacheTime(cfg, request, c.route)
	if _, refused := known.Facts.Remedy(transport.FieldCacheTTL); refused && p.cache != "" {
		p.cache = transportconfig.CacheShort
	}
	tools, aliases := transport.Reserved(request.Tools, spec.ReservedTools)
	p.aliases = aliases
	p.chosen = choiceOf(choiceAsked(request.Extra))
	p.body = c.body(p, tools)
	p.headers = map[string]string{}
	// The extra_body table the request merges: the fields the kind adds for the request, the kind's extra fields, then the provider's and its
	// model's, then the one nested in the request's fields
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
	// The provider's extra_body fields, then its model's, go over the request as it was built and under the request's own fields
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
	p.refused = transport.Refused{Route: c.route, Model: model, Spec: spec, Classify: request.Classify, Sent: p.body, Known: known}
	return p, nil
}

// Fields a Converse request carries as the model's own, whose refusal is kept under the field's own path
var ownFields = []string{provider.FieldThinking, "output_config", fieldReasoningConfig}

// The word a refusal names the lifetime of a cache marker by
var lifetimeNamed = regexp.MustCompile(`(?i)\bttl\b`)

// asksLifetime reports whether a cachePoint marker of the body asks a lifetime of its own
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

// readConverse reads the refusals of what only this wire builds: the cachePoint markers of one section, a tool choice the model does not
// take, and the model's own reasoning fields, kept under their own paths so the next request asks the other form of reasoning or none.
func readConverse(failure *provider.APIError, sent map[string]any, facts provider.Facts) []transport.Lesson {
	text := failure.Message + " " + fmt.Sprint(failure.Err)
	// A model that takes cachePoint markers but not the longer lifetime refuses the ttl they ask, which the next request leaves to the
	// default five minutes, its markers kept
	if lifetimeNamed.MatchString(text) && asksLifetime(sent) {
		return []transport.Lesson{{Field: transport.FieldCacheTTL, Remedy: provider.UseValue(transportconfig.CacheShort)}}
	}
	if placement := refusedPlacement(text); placement != "" {
		return []transport.Lesson{{Field: markerField(placement), Remedy: provider.RemedyDrop}}
	}
	// Bedrock takes a forced tool choice for some models alone, and its refusal names the field, such as toolConfig.toolChoice.any: the next
	// request leaves the choice to the model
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
	// A request of the flex tier, which Bedrock is not said to leave for another by itself, waits out a short wait its refusal asks or goes
	// at the usual tier, its answer saying so in Refused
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
		// The tier is read from the body sent, which holds the fields that the provider's settings add as well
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
			transport.Say(fn, provider.EventStatus, "The provider turned down part of the request, so it is sent again with that part changed.")
			if p, err = c.build(ctx, request, known, slower.Refused()); err != nil {
				return nil, err
			}
			continue
		}
		if redactedRefusal.MatchString(text) && !resent["redacted"] {
			if body, changed := stripRedacted(p.body); changed {
				resent["redacted"] = true
				log.Warn().Str("model", p.model).Msg("A model's replayed redacted reasoning was refused, because it is sealed to the model " +
					"that made it, so the request is sent once more without it")
				p.body = body
				continue
			}
		}
		if _, off := c.r.unstreamed.Load(c.key()); !off && denied(text) {
			c.r.unstreamed.Store(c.key(), true)
			log.Info().Msg("bedrock: converse_stream denied by IAM — using non-streaming converse() for this session.")
			transport.Say(fn, provider.EventStatus, deniedNotice)
			continue
		}
		return nil, err
	}
}

// Whether IAM refused the streaming call, which the session then stops making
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

// HTTP request of the body at the model's operation, signed when the route signs, otherwise carrying its API key as its provider sets
func (c *client) request(ctx context.Context, p *prepared, operation string) (*http.Request, []byte, error) {
	payload, err := json.Marshal(p.body)
	if err != nil {
		return nil, nil, fmt.Errorf("The request to Bedrock could not be built: %w", err)
	}
	header, err := c.header(p)
	if err != nil {
		return nil, nil, err
	}
	return c.signed(ctx, strings.TrimRight(c.route.BaseURL, "/")+aws.ModelPath(p.model, operation), header, payload)
}

// header returns the headers of the request but its credential: its content type and user agent, the route's headers, those the kind and
// the request's fields set, and those every request to the provider carries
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

// signed returns the POST of the payload to the address with the headers, signed when the route signs, otherwise carrying its API key as
// its provider sets
func (c *client) signed(ctx context.Context, address string, header http.Header, payload []byte) (*http.Request, []byte, error) {
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	call.Header = header
	if c.route.Sign != nil {
		if err := c.route.Sign(call, payload); err != nil {
			return nil, nil, fmt.Errorf("The request to %s could not be signed: %w", c.route.Provider, err)
		}
	} else {
		c.route.KeyForm().Set(call.Header, c.route.APIKey)
	}
	return call, payload, nil
}

// Error of a refused call, its AWS error code and message read into the shape the classifier reads
func refusal(p *prepared, response *http.Response, data []byte) *provider.APIError {
	code, message := aws.ErrorOf(response.Header, response.StatusCode, data)
	body, _ := json.Marshal(transport.ErrorBody(map[string]any{"code": code, "message": cmp.Or(message, string(data))}, response.StatusCode))
	failure := p.refused.HTTP(response.StatusCode, body, response.Header)
	if message != "" && !strings.Contains(failure.Message, code) {
		failure.Message = code + ": " + failure.Message
	}
	return failure
}

// One streamed attempt: the reply, whether any of it reached the user, and the error that ended it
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
	// A stream that ended before messageStop is closed early, unless it holds whole tool calls and none still being written, which run as
	// they came
	if !s.stopped && (s.tool != nil || len(s.parts.calls) == 0) {
		return nil, s.delivered, p.refused.Closed()
	}
	reply := s.parts.build(p, s.ordered(), s.usage, s.reason)
	identify(p, reply, response.Header, response.StatusCode, s.metadata)
	return reply, s.delivered, nil
}

// Header of the request id AWS gives each answer, which names the request to AWS support
const requestIDHeader = "x-amzn-RequestId"

// identify gives the reply what names it: the answer's headers, the request id AWS gives it, who served it behind a router as the answer
// says, and the model that served it, which a routing proxy's headers name, otherwise the model an application inference profile serves
func identify(p *prepared, reply *provider.Response, header http.Header, status int, answer map[string]any) {
	reply.Header = header
	reply.ID = strings.TrimSpace(header.Get(requestIDHeader))
	reply.Upstream = transport.Upstream(answer)
	reply.Model = transport.Served(header, status, p.foundation, p.spec.ServedHeaders)
}

// One Converse call that isn't streamed, waited on under the silent request limit, scaled by the hops its output budget may take
func (c *client) complete(ctx context.Context, p *prepared, fn provider.StreamFunc) (*provider.Response, error) {
	timeouts, quiet := p.limits.Stream(ctx), p.limits.Quiet(ctx, p.call.Ask.Requested(), p.hops)
	if p.call.Facts.AskedTier(p.body) == "flex" {
		timeouts, quiet = timeouts.Flex(), quiet.Flex()
	}
	// The answer opens in the goroutine Await runs the call in, so its consumer is told it in turn with the wait's lines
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

// whole reads the answer of a Converse call that isn't streamed: its refusal, a body that is no JSON or holds no output, or its reply
func (c *client) whole(ctx context.Context, p *prepared, response *http.Response) (*provider.Response, error) {
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, p.refused.Transport(ctx, transport.Timed(err, transport.PhaseRead))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, refusal(p, response, data)
	}
	answer, ok := decoded(data)
	if !ok {
		return nil, p.refused.Stream(transport.FrameError(string(data), response.Header))
	}
	if _, ok := answer["output"]; !ok {
		return nil, p.refused.Empty("Bedrock sent back a reply with nothing in it. Send your message again.", nil)
	}
	reply := c.normalize(p, answer)
	identify(p, reply, response.Header, response.StatusCode, answer)
	return reply, nil
}

// Reply of a whole Converse answer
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

// What a reply is put together from
type parts struct {
	texts []string
	calls []*sessionsv1.ToolCall
	// Redacted reasoning of the reply, base64 encoded
	redacted []any
}

func (r *parts) call(id, name string, input any) {
	args, err := json.Marshal(input)
	if err != nil {
		args = []byte("{}")
	}
	r.calls = append(r.calls, &sessionsv1.ToolCall{Id: id, Name: name, Arguments: string(args)})
}

// Folds a reasoning payload into the reply and the block it came in, nested or flat. The text it added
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

// Reply of the ordered blocks: its text, its reasoning, its tool calls, the details replayed with it stamped with the model that made it.
// The text of reasoning that came unsigned is kept with the profile's secrets masked, as a reply's text is, while signed and redacted
// reasoning is kept byte for byte, as the model checks it when it gets it back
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
	finish, ok := finishes[stop]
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
		// The tier the answer says served it, otherwise the one asked, which nothing said was left
		reply.Usage = &provider.Usage{Input: count("inputTokens"), CacheRead: count("cacheReadInputTokens"),
			CacheWrite: max(count("cacheWriteInputTokens"), split), Output: count("outputTokens"),
			Tier: cmp.Or(transport.Text(usage["serviceTier"]), p.call.Facts.AskedTier(p.body)), Writes: writes}
	}
	return reply
}

// lifetimes returns the cache writes of a Converse usage split by the lifetime they were written for, as its cacheDetails list them
// (docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_CacheDetail.html), and what the split adds up to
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

// Tier an answer says served the request: the serviceTier {"type": ...} of a Converse answer as the API reference gives it
// (docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html), read the same way from the metadata event of a stream that
// carries one. Empty where it says none
func tierOf(answer map[string]any) string {
	shape, _ := answer["serviceTier"].(map[string]any)
	return strings.ToLower(strings.TrimSpace(transport.Text(shape["type"])))
}

// Live state of one ConverseStream reply
type stream struct {
	p      *prepared
	fn     provider.StreamFunc
	header http.Header
	parts  *parts
	blocks map[int]map[string]any
	// Block a delta without an index goes to, and whether one is open
	current int
	open    bool
	tool    map[string]string
	text    []string
	// A tool call began, so text after it isn't shown
	calling   bool
	stopped   bool
	reason    string
	usage     map[string]any
	delivered bool
	// The stream's metadata event whole, the fields a router names who served the reply in among them
	metadata map[string]any
}

func newStream(p *prepared, fn provider.StreamFunc, header http.Header) *stream {
	return &stream{p: p, fn: fn, header: header, parts: &parts{}, blocks: map[int]map[string]any{}}
}

// Error the consumer of the stream's events returned, which ends the stream as it is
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

// Block index of an event, a new one for a block that names none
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

// One event of the stream: whether it was output, whether reading stops, and the error it carries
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
			s.tool = map[string]string{"id": transport.Text(tu["toolUseId"]), "name": transport.Text(tu["name"])}
			s.blocks[i] = toolUse(s.tool["id"], s.tool["name"], map[string]any{})
			name := s.tool["name"]
			if original, ok := s.p.aliases[name]; ok {
				name = original
			}
			if err := s.emit(provider.EventToolStart, name); err != nil {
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
		case delta["toolUse"] != nil && s.tool != nil:
			tu, _ := delta["toolUse"].(map[string]any)
			s.tool["input"] += transport.Text(tu["input"])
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
		if s.tool != nil {
			input := arguments(s.tool["input"])
			if strings.TrimSpace(s.tool["input"]) == "" {
				input = map[string]any{}
			}
			s.parts.call(s.tool["id"], s.tool["name"], input)
			if b, ok := s.blocks[i]; ok {
				if tu, ok := b["toolUse"].(map[string]any); ok {
					tu["input"] = input
				}
			}
			s.tool = nil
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

// Blocks of the reply in their order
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

// choiceAsked returns the tool choice the request's fields ask: the top-level one, otherwise the one among the fields nested in its
// extra_body. nil when they ask none
func choiceAsked(extra map[string]any) any {
	if value, ok := extra["tool_choice"]; ok {
		return value
	}
	if nested, ok := extra["extra_body"].(map[string]any); ok {
		return choiceAsked(nested)
	}
	return nil
}

// owned returns the fields of the body the request's tool choice decides, which a provider's extra_body leaves as the request has them:
// the whole toolConfig for a choice of none, which goes without tools, and the choice in it for any other choice
func owned(chosen choice) map[string]any {
	switch chosen.kind {
	case "":
		return nil
	case "none":
		return map[string]any{"toolConfig": true}
	}
	return map[string]any{"toolConfig": map[string]any{"toolChoice": true}}
}

// over puts the request's own fields over the body: those nested in its extra_body, then its other fields over them, but the tool choice,
// which goes in the toolConfig since Converse refuses a tool_choice field, and the extra_headers, which go with the request as headers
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

// headersOf returns the headers the request's fields add, such as those a service tier is asked with: the extra_headers nested in its
// extra_body, then its own over them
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

// layer puts the provider's fields into the body: an object into the body's object key by key, a list after the entries of the body's
// list, any other value in place of the body's. A field own holds keeps what the body has, and stays out of a body without it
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

// joined returns the body's list with each of the provider's entries the list does not hold already after it
func joined(held, list []any) []any {
	out := slices.Clone(held)
	for _, entry := range list {
		if !slices.ContainsFunc(out, func(have any) bool { return reflect.DeepEqual(have, entry) }) {
			out = append(out, cloned(entry))
		}
	}
	return out
}

// cloned returns a copy of a value the settings or the request hold, its objects and lists copied all the way down, so the body sent
// never changes them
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

// told passes the events of one attempt to its consumer one at a time, whichever goroutine of the attempt tells them, and none once the
// attempt ended
type told struct {
	mu    sync.Mutex
	fn    provider.StreamFunc
	ended bool
}

// stream returns the consumer as the attempt tells it its events, nil for none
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

// opened tells the consumer that an answer of the provider arrived, with its headers, before its status is judged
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
