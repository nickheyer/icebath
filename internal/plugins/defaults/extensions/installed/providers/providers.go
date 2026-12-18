// Package providers registers model providers declared by profile extensions.
// Requests are routed through standard provider modes or handled directly by the extension's event stream.
package providers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
	"github.com/nickheyer/icebath/v2/internal/transport"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// kind is the extension protocol identifier for model providers.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.ModelProvider{}) })

// wire is the API mode used when an extension handles requests directly.
const wire provider.APIMode = "extension"

// Extension authentication modes beyond standard API keys.
const (
	keyless = "none"
	signed  = "sign_in"
)

const (
	// Stream timeouts for starting a request and polling for events.
	startLimit = 2 * time.Minute
	nextLimit  = 5 * time.Minute
	// RPC timeouts for quick metadata calls and request preparation.
	quick   = 10 * time.Second
	prepare = 2 * time.Minute
)

// requested is the monitoring event name for extension provider requests.
const requested = "icebath.extensions.provider.request"

type providers struct {
	host     *extensions.Extensions
	kinds    *provider.Registry
	measures *monitoring.Registry
}

func Register(registry *provider.Registry, wires *transport.Registry, catalog *models.Registry, accounts *credentials.Registry,
	counted *tokenizers.Registry, kinds *extensions.Registry, checks *doctor.Registry, measures *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "model provider", Spec: &protocolv1.ModelProvider{}, Grant: "provider",
		Trust:   "Acts as a model provider: receives every request, including session messages, tool definitions, and account keys.",
		Private: true}}})
	p := &providers{host: kinds.Host(), kinds: registry, measures: measures}
	registry.Register(p)
	wires.Register(p)
	catalog.Register(p)
	accounts.Register(p)
	counted.Register(p)
	checks.Register(p)
	measures.Register(p)
}

func (p *providers) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.provider", Title: "Extension model providers", Area: doctor.AreaModels, Order: 15,
		Run: p.check}}
}

// check verifies that configured extension providers belong to enabled extensions and are running.
func (p *providers) check(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	offered := map[string]offer{}
	for _, o := range p.offered(cfg.Profile()) {
		offered[o.name] = o
	}
	for _, instance := range p.kinds.Instances(cfg) {
		o, ours := offered[instance.Spec.Name]
		switch {
		case ours:
			title := o.extension.Title()
			if held := p.held(cfg.Profile(), o.extension.Name); held != nil {
				out = append(out, doctor.Finding{Status: doctor.Fail, Text: instance.Label() + " cannot serve requests because extension " + title +
					" stopped", Detail: doctor.Said(held), Key: "stopped:" + instance.ID,
					Fix: "Check its log in /extensions, then restart it there or run doctor repair.",
					Repair: func(context.Context) (string, error) {
						return "Restarted " + title, p.host.Restart(cfg, o.extension.Name)
					}})
				continue
			}
			out = append(out, doctor.Finding{Status: doctor.Good, Text: instance.Label() + " is provided by extension " + title,
				Key: "from:" + instance.ID})
		case !instance.Known:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: instance.Label() + " uses provider type " + instance.Spec.Name +
				", which is not provided by any built-in plugin or enabled extension", Key: "unknown:" + instance.ID,
				Fix: "Enable the extension that provides it in /extensions, or remove the provider in /providers."})
		}
	}
	return out, nil
}

// held returns the error preventing an extension from restarting, or nil if it is ready.
func (p *providers) held(profile, extension string) error {
	for _, guest := range p.host.Known(profile) {
		if guest.Extension().Name == extension {
			return guest.Held()
		}
	}
	return nil
}

// offer describes a model provider registered by an extension.
type offer struct {
	extension *extensions.Extension
	profile   string
	key       string
	spec      *protocolv1.ModelProvider
	name      string
}

// offered returns all valid, deduplicated provider registrations for a profile, sorted by extension name.
func (p *providers) offered(profile string) []offer {
	guests := p.host.Known(profile)
	slices.SortFunc(guests, func(a, b *extensions.Guest) int { return strings.Compare(a.Extension().Name, b.Extension().Name) })
	var out []offer
	taken := map[string]bool{}
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.ModelProvider](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if !config.Named(name) || taken[name] {
				continue
			}
			taken[name] = true
			out = append(out, offer{extension: guest.Extension(), profile: profile, key: item.Key, spec: item.Spec, name: name})
		}
	}
	return out
}

// find looks up a provider registration in the given profile, falling back to other profiles.
func (p *providers) find(profile, name string) (offer, bool) {
	for _, o := range p.offered(profile) {
		if o.name == name {
			return o, true
		}
	}
	for _, other := range p.host.Profiles() {
		if other == profile {
			continue
		}
		for _, o := range p.offered(other) {
			if o.name == name {
				return o, true
			}
		}
	}
	return offer{}, false
}

// Specs returns nil because extension providers are registered dynamically.
func (*providers) Specs() []provider.Spec { return nil }

// Live returns provider specs across all initialized profiles, prioritizing the active profile and warming it in the background if uninitialized.
func (p *providers) Live() []provider.Spec {
	profiles := p.host.Profiles()
	if len(profiles) == 0 {
		p.host.Go(func() { p.host.Guests(p.host.Config("")) })
		return nil
	}
	current := p.host.Config("").Profile()
	slices.SortStableFunc(profiles, func(a, b string) int {
		switch {
		case a == current && b != current:
			return -1
		case b == current && a != current:
			return 1
		}
		return 0
	})
	var out []provider.Spec
	seen := map[string]bool{}
	for _, profile := range profiles {
		for _, o := range p.offered(profile) {
			if !seen[o.name] {
				seen[o.name] = true
				out = append(out, p.spec(o))
			}
		}
	}
	return out
}

// format resolves the provider API mode from the spec, defaulting to extension-managed streaming.
func format(spec *protocolv1.ModelProvider) provider.APIMode {
	switch mode := provider.APIMode(strings.TrimSpace(spec.GetWire())); mode {
	case provider.ModeChatCompletions, provider.ModeAnthropicMessages, provider.ModeCodexResponses, provider.ModeGeminiNative,
		provider.ModeBedrockConverse:
		return mode
	}
	return wire
}

// spec converts an extension provider offer into a provider.Spec.
func (p *providers) spec(o offer) provider.Spec {
	spec, title := o.spec, o.extension.Title()
	out := provider.Spec{Name: o.name, DisplayName: cmp.Or(spec.GetTitle(), o.name), Description: cmp.Or(spec.GetAbout(), "Provided by extension "+title),
		SignupURL: spec.GetSite(), Aliases: spec.GetAliases(), BaseURL: spec.GetBaseUrl(), BaseURLEnv: spec.GetBaseUrlEnv(),
		ModelsURL: spec.GetModelsUrl(), Mode: format(spec), Auth: provider.AuthAPIKey, KeyEnv: spec.GetKeyEnv(), Headers: spec.GetHeaders(),
		Local: spec.GetLocal(), Aggregator: spec.GetAggregator(), Vision: spec.GetVision(), OmitTemperature: spec.GetOmitTemperature(),
		DefaultMaxTokens: int(spec.GetDefaultMaxTokens()), ReservedTools: spec.GetReservedTools(), ShortToolIDs: spec.GetShortToolIds()}
	switch strings.TrimSpace(spec.GetAuth()) {
	case keyless:
		out.Auth = provider.AuthNone
	case signed:
		out.Auth, out.SignIn = provider.AuthOAuth, true
	}
	if header := provider.KeyHeader(strings.ToLower(strings.TrimSpace(spec.GetKeyHeader()))); header.Known() {
		out.KeyHeader = header
	}
	if spec.GetPrepares() {
		out.Prepare = func(ctx context.Context, cfg *config.Config, route provider.Route, request *provider.Request,
			emit provider.StreamFunc) (provider.Route, error) {
			var prepared protocolv1.ProviderPrepared
			asked := &protocolv1.ProviderPrepare{Route: carriedRoute(route), Session: request.SessionID}
			if err := p.call(ctx, cfg, o, asked, &prepared, prepare); err != nil {
				return route, p.failed(route, request.Model, err)
			}
			for _, line := range prepared.GetStatus() {
				if line = strings.TrimSpace(line); line != "" {
					emit(provider.StreamEvent{Kind: provider.EventStatus, Text: line})
				}
			}
			route.BaseURL = cmp.Or(strings.TrimRight(prepared.GetBaseUrl(), "/"), route.BaseURL)
			route.APIKey = cmp.Or(prepared.GetApiKey(), route.APIKey)
			return route, nil
		}
	}
	if spec.GetAsksHeaders() {
		out.RequestHeaders = func(call *provider.Call) map[string]string {
			var set protocolv1.ProviderHeaderSet
			if p.call(call.Context, call.Config, o, &protocolv1.ProviderHeaders{Call: carriedCall(call)}, &set, quick) != nil {
				return nil
			}
			return set.GetHeaders()
		}
	}
	if spec.GetAsksBody() {
		out.ExtraBody = func(call *provider.Call) map[string]any {
			var fields protocolv1.ProviderFields
			if p.call(call.Context, call.Config, o, &protocolv1.ProviderBody{Call: carriedCall(call)}, &fields, quick) != nil {
				return nil
			}
			return fields.GetFields().AsMap()
		}
	}
	if spec.GetRewrites() {
		out.Messages = func(call *provider.Call, messages []map[string]any) []map[string]any {
			asked := &protocolv1.ProviderMessages{Call: carriedCall(call)}
			for _, message := range messages {
				asked.Messages = append(asked.Messages, structOf(message))
			}
			var rewritten protocolv1.ProviderMessageList
			if p.call(call.Context, call.Config, o, asked, &rewritten, quick) != nil || len(rewritten.GetMessages()) == 0 {
				return messages
			}
			out := make([]map[string]any, 0, len(rewritten.GetMessages()))
			for _, message := range rewritten.GetMessages() {
				out = append(out, message.AsMap())
			}
			return out
		}
	}
	return out
}

// priced converts a protocol price message into a provider.Price, or returns nil if unset.
func priced(price *protocolv1.ProviderPrice) *provider.Price {
	if price == nil || price.GetInput() == "" && price.GetOutput() == "" && price.GetRequest() == "" {
		return nil
	}
	return &provider.Price{Input: price.GetInput(), Output: price.GetOutput(), CacheRead: price.GetCacheRead(), CacheWrite: price.GetCacheWrite(),
		Request: price.GetRequest()}
}

// structOf converts a JSON map into a protobuf Struct, returning an empty struct on error.
func structOf(value map[string]any) *structpb.Struct {
	out := &structpb.Struct{}
	data, err := json.Marshal(value)
	if err == nil {
		protojson.Unmarshal(data, out)
	}
	return out
}

func carriedRoute(route provider.Route) *protocolv1.ProviderRoute {
	return &protocolv1.ProviderRoute{Provider: route.Provider, Model: route.Model, BaseUrl: route.BaseURL, ApiKey: route.APIKey,
		Headers: route.Headers, Account: route.Account}
}

func carriedCall(call *provider.Call) *protocolv1.ProviderCall {
	return &protocolv1.ProviderCall{Route: carriedRoute(call.Route), Model: call.Model, Session: call.SessionID, Source: call.Source,
		UserTurn: call.UserTurn, Effort: call.Ask.Effort}
}

// settings returns the request config, or the active profile's config if nil.
func (p *providers) settings(cfg *config.Config) *config.Config {
	if cfg != nil {
		return cfg
	}
	return p.host.Config("")
}

// call invokes an RPC on the extension providing the offer, restarting it if needed.
func (p *providers) call(ctx context.Context, cfg *config.Config, o offer, request, result proto.Message, limit time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg = p.settings(cfg)
	extension := o.extension.Name
	if found, ok := p.find(cfg.Profile(), o.name); ok {
		extension = found.extension.Name
	}
	guest, err := p.host.Up(cfg, extension)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind(), o.key, request, result, limit)
}

// failed wraps an extension error as a provider.APIError so retries and fallbacks handle it like a backend error.
func (p *providers) failed(route provider.Route, model string, err error) error {
	if failure, ok := errors.AsType[*provider.APIError](err); ok {
		return failure
	}
	return &provider.APIError{Provider: cmp.Or(route.Provider, route.Spec), Model: model, Kind: provider.ErrServer, Own: true,
		Message: "Extension handling " + cmp.Or(route.Provider, route.Spec) + " requests failed: " + err.Error(), Err: err}
}

func (p *providers) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{wire: func(route provider.Route) (provider.Client, error) {
		return &client{of: p, route: route}, nil
	}}
}

// client implements provider.Client for extension-handled requests.
type client struct {
	of    *providers
	route provider.Route
}

func (c *client) Route() provider.Route { return c.route }

// offer resolves the route's provider offer for the config, or returns an APIError if missing.
func (c *client) offer(cfg *config.Config) (offer, error) {
	o, ok := c.of.find(cfg.Profile(), c.route.Spec)
	if !ok {
		return offer{}, &provider.APIError{Provider: cmp.Or(c.route.Provider, c.route.Spec), Model: c.route.Model, Kind: provider.ErrInvalidRequest,
			Own: true, Message: "No enabled extension in this profile provides " + c.route.Spec + ". Enable it in /extensions, or select another " +
				"model with /model."}
	}
	return o, nil
}

// carried converts a provider.Request into the protocol ProviderRequest message.
func (c *client) carried(request *provider.Request) *protocolv1.ProviderRequest {
	out := &protocolv1.ProviderRequest{Route: carriedRoute(c.route), Model: cmp.Or(request.Model, c.route.Model), Messages: request.Messages,
		MaxTokens: int32(request.MaxTokens), Effort: request.Reasoning.Effort, Temperature: request.Temperature, Session: request.SessionID,
		StaticSystemPrefix: request.StaticSystemPrefix, UserTurn: request.UserTurn, Source: request.Source}
	for _, tool := range request.Tools {
		out.Tools = append(out.Tools, structOf(tool))
	}
	if request.Format != nil {
		out.Format = &protocolv1.ProviderFormat{Name: request.Format.Name, Schema: structOf(request.Format.Schema), Strict: request.Format.Strict}
	}
	if len(request.Extra) > 0 {
		out.Extra = structOf(request.Extra)
	}
	return out
}

// events maps extension stream event names to provider.EventKind, built on first use.
var events = sync.OnceValue(func() map[string]provider.EventKind {
	return map[string]provider.EventKind{"text": provider.EventTextDelta, "reasoning": provider.EventReasoningDelta,
		"status": provider.EventStatus, "wait": provider.EventWait, "activity": provider.EventActivity, "tool_start": provider.EventToolStart}
})

func (c *client) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	began := time.Now()
	response, err := c.stream(ctx, request, fn)
	c.of.told(began, err)
	return response, err
}

func (c *client) stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	cfg := c.of.settings(request.Config)
	o, err := c.offer(cfg)
	if err != nil {
		return nil, err
	}
	guest, err := c.of.host.Up(cfg, o.extension.Name)
	if err != nil {
		return nil, c.of.failed(c.route, request.Model, err)
	}
	var streaming protocolv1.ProviderStreaming
	if err := guest.Call(ctx, kind(), o.key, &protocolv1.ProviderStream{Request: c.carried(request)}, &streaming, startLimit); err != nil {
		return nil, c.of.failed(c.route, request.Model, err)
	}
	handle := streaming.GetHandle()
	// Notify the extension to abort request processing when the stream terminates early.
	stop := func() {
		halt, cancel := context.WithTimeout(context.Background(), quick)
		defer cancel()
		guest.Ask(halt, kind(), o.key, &protocolv1.ProviderStop{Handle: handle}, nil, quick)
	}
	for {
		var got protocolv1.ProviderEvents
		if err := guest.Call(ctx, kind(), o.key, &protocolv1.ProviderNext{Handle: handle}, &got, nextLimit); err != nil {
			if ctx.Err() != nil {
				stop()
				return nil, ctx.Err()
			}
			return nil, c.of.failed(c.route, request.Model, err)
		}
		for _, event := range got.GetEvents() {
			said, ok := events()[event.GetKind()]
			if !ok || fn == nil {
				continue
			}
			if err := fn(provider.StreamEvent{Kind: said, Text: event.GetText()}); err != nil {
				stop()
				return nil, err
			}
		}
		if failure := got.GetFailure(); failure != nil {
			return nil, c.refused(request, failure)
		}
		if got.GetDone() {
			return c.response(got.GetResponse()), nil
		}
	}
}

// refused converts a protocol ProviderFailure into a provider.APIError.
func (c *client) refused(request *provider.Request, failure *protocolv1.ProviderFailure) *provider.APIError {
	status := int(failure.GetStatus())
	kind := provider.ErrorKind(strings.TrimSpace(failure.GetKind()))
	switch kind {
	case provider.ErrAuth, provider.ErrRateLimit, provider.ErrContextOverflow, provider.ErrInvalidRequest, provider.ErrModelNotFound,
		provider.ErrServer, provider.ErrNetwork, provider.ErrContentFilter, provider.ErrEmptyResponse, provider.ErrQuota:
	default:
		kind = provider.KindOf(status)
	}
	return &provider.APIError{Provider: cmp.Or(c.route.Provider, c.route.Spec), Model: cmp.Or(request.Model, c.route.Model), StatusCode: status,
		Message: failure.GetMessage(), RetryAfter: failure.GetRetryAfter().AsDuration(), Kind: kind, Type: failure.GetType(), Code: failure.GetCode()}
}

// response converts a protocol ProviderResponse into a provider.Response.
func (c *client) response(answered *protocolv1.ProviderResponse) *provider.Response {
	// Ensure a non-nil assistant message so the turn loop can populate it.
	message := answered.GetMessage()
	if message == nil {
		message = &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT}
	}
	out := &provider.Response{Message: message, FinishReason: answered.GetFinishReason(), Model: answered.GetModel(),
		Compacted: answered.GetCompacted()}
	if usage := answered.GetUsage(); usage != nil {
		out.Usage = &provider.Usage{Input: usage.GetInput(), CacheRead: usage.GetCacheRead(), CacheWrite: usage.GetCacheWrite(),
			Output: usage.GetOutput(), Reasoning: usage.GetReasoning(), Tier: usage.GetTier()}
	}
	if headers := answered.GetHeaders(); len(headers) > 0 {
		out.Header = http.Header{}
		for name, value := range headers {
			out.Header.Set(name, value)
		}
	}
	return out
}

// Count returns the request token count using the extension's tokenizer RPC.
func (c *client) Count(ctx context.Context, request *provider.Request) (int, error) {
	cfg := c.of.settings(request.Config)
	o, err := c.offer(cfg)
	if err != nil {
		return 0, err
	}
	if !o.spec.GetCounts() {
		return 0, provider.ErrNoCount
	}
	var counted protocolv1.ProviderCounted
	if err := c.of.call(ctx, cfg, o, &protocolv1.ProviderCount{Request: c.carried(request)}, &counted, quick); err != nil {
		return 0, err
	}
	return int(counted.GetTokens()), nil
}

// Kinds returns all unique provider names registered across initialized profiles.
func (p *providers) Kinds() []string {
	var out []string
	for _, profile := range p.host.Profiles() {
		for _, o := range p.offered(profile) {
			if !slices.Contains(out, o.name) {
				out = append(out, o.name)
			}
		}
	}
	return out
}

// of resolves the offer for a route within the given config.
func (p *providers) of(cfg *config.Config, route provider.Route) (offer, bool) {
	if cfg == nil {
		return offer{}, false
	}
	return p.find(cfg.Profile(), route.Spec)
}

// List returns model facts for the route's provider, querying the extension if supported or using its declared list.
func (p *providers) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	o, ok := p.of(env.Config, env.Route)
	if !ok {
		return nil, false
	}
	stated := o.spec.GetModels()
	if o.spec.GetLists() {
		var list protocolv1.ProviderModelList
		if err := p.call(ctx, env.Config, o, &protocolv1.ProviderModels{Route: carriedRoute(env.Route)}, &list, quick); err == nil {
			stated = list.GetModels()
		} else {
			log.Debug().Str("provider", o.name).Err(err).Msg("Extension model listing failed, falling back to declared models")
		}
	}
	rows := make([]provider.Facts, 0, len(stated))
	for _, model := range stated {
		if strings.TrimSpace(model.GetId()) != "" {
			rows = append(rows, factsOf(model))
		}
	}
	return rows, len(rows) > 0
}

// factsOf converts a protocol ProviderModel into provider.Facts.
func factsOf(model *protocolv1.ProviderModel) provider.Facts {
	efforts := slices.Clone(model.GetEfforts())
	facts := provider.Facts{ID: strings.TrimSpace(model.GetId()), Title: model.GetTitle(), Kind: strings.ToLower(strings.TrimSpace(model.GetKind())),
		Vendor: model.GetVendor(), Window: int(model.GetContext()), MaxInput: int(model.GetMaxInput()), MaxOutput: int(model.GetOutput()),
		CompactAt: int(model.GetCompactAt()), Tools: support(model.GetTools()), Temperature: support(model.GetTemperature()),
		Structured: support(model.GetStructuredOutput()), Price: priced(model.GetPrice()), Rank: int(model.GetRank()), Hidden: model.GetHidden(),
		Deprecated: model.GetDeprecated(), Default: model.GetDefault(),
		Reasoning: provider.Reasoning{Known: true, Takes: len(efforts) > 0 || model.GetReasoningMandatory(), Mandatory: model.GetReasoningMandatory(),
			Efforts: efforts, Default: strings.ToLower(strings.TrimSpace(model.GetDefaultEffort()))}}
	if model.GetVision() {
		facts.Inputs = []string{"text", "image"}
	}
	return facts
}

// support maps a protocol Support enum to a provider.Tri.
func support(stated protocolv1.Support) provider.Tri {
	switch stated {
	case protocolv1.Support_SUPPORT_YES:
		return provider.Yes
	case protocolv1.Support_SUPPORT_NO:
		return provider.No
	}
	return provider.Unknown
}

// Credential resolves the credential for an extension provider account.
func (p *providers) Credential(account credentials.Account) (credentials.Credential, bool) {
	o, ok := p.find(account.Fields.Profile(), account.Spec())
	if !ok {
		return credentials.Credential{}, false
	}
	if strings.TrimSpace(o.spec.GetAuth()) == keyless {
		return credentials.Credential{Auth: provider.AuthNone, Origin: credentials.Unneeded}, true
	}
	return account.Lookup(providerconfig.APIKeyField, o.spec.GetKeyEnv()...)
}

// framings maps chat framing names to tokenizers.Chat values, built on first use.
var framings = sync.OnceValue(func() map[string]tokenizers.Chat {
	return map[string]tokenizers.Chat{"template": tokenizers.Template, "openai": tokenizers.OpenAI, "plain": tokenizers.Plain}
})

func (p *providers) Tokenizers(_ context.Context, cfg *config.Config, route provider.Route) []tokenizers.Source {
	o, ok := p.of(cfg, route)
	if !ok {
		return nil
	}
	// Prioritize model-specific tokenizers before generic fallbacks.
	var own, every []tokenizers.Source
	for _, tokenizer := range o.spec.GetTokenizers() {
		model := tokenizer.GetModel()
		if model != "" && model != route.Model {
			continue
		}
		source := tokenizers.Source{Encoding: tokenizer.GetEncoding(), Repo: tokenizer.GetRepo(), Revision: tokenizer.GetRevision(),
			Chat: framings()[strings.ToLower(strings.TrimSpace(tokenizer.GetChat()))]}
		switch {
		case source.Encoding == "" && source.Repo == "":
		case model != "":
			own = append(own, source)
		default:
			every = append(every, source)
		}
	}
	return append(own, every...)
}

// told records request duration and outcome metrics.
func (p *providers) told(began time.Time, err error) {
	host := p.measures.Host()
	if host == nil {
		return
	}
	event := monitoring.Event{Name: requested, Labels: map[string]string{"outcome": "ok"},
		Values: map[string]float64{"duration": time.Since(began).Seconds()}}
	if err != nil {
		event.Labels["outcome"], event.Cause = "failed", monitoring.Classify(err.Error())
	}
	host.Tell(event)
}

func (*providers) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: requested, About: "Extension model provider request completed", Severity: monitoring.Info,
		Labels: []monitoring.Label{{Name: "outcome", Values: []string{"ok", "failed"}}}, Values: []string{"duration"}}}
}

func (*providers) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "outcome", Values: []string{"ok", "failed"}}}
	return []monitoring.Metric{
		{Name: "icebath.extensions.provider.requests", About: "Total requests handled by extension model providers", Unit: "{request}",
			Kind: monitoring.Counter, Labels: labels, From: requested},
		{Name: "icebath.extensions.provider.request.duration", About: "Duration of extension model provider requests",
			Unit: "s", Kind: monitoring.Histogram, Labels: labels, From: requested, Value: "duration"},
	}
}
