// Kinds of model provider the code of the extensions of the profiles registers, each one a profile adds as it adds one of icebath's own:
// its requests sent over one of icebath's wires at the address the extension names with the quirks it declares, or carried by the
// extension itself as a stream of icebath's own events. Its models, their windows, prices and efforts, its credentials and the tokenizers
// its models count with. A request whose extension stopped starts it again. One that fails as the extension stops fails as a provider's
// failure of its own, which the retries and the fallbacks of the session take as they take any provider's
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
)

// Kind of the model providers of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.ModelProvider{})

// Request format of the providers whose extension carries each request itself
const wire provider.APIMode = "extension"

// Ways the accounts of a provider of an extension sign in beside an API key, as its spec names them: none, and a sign-in of an extension
const (
	keyless = "none"
	signed  = "sign_in"
)

const (
	// Longest a stream may take to start, and one ask of what came of it, which waits a little for something to come
	startLimit = 2 * time.Minute
	nextLimit  = 5 * time.Minute
	// Longest a question of the spec may take: readying a request, its headers and body, its messages, a count or a models listing
	quick   = 10 * time.Second
	prepare = 2 * time.Minute
	// How long a models listing is kept before it is asked again
	listed = 10 * time.Minute
)

// Events of each request a provider of an extension carried
const requested = "icebath.extensions.provider.request"

type providers struct {
	host     *extensions.Extensions
	kinds    *provider.Registry
	measures *monitoring.Registry
	mu       sync.Mutex
	// Models listings asked of the extensions, by profile, kind and address
	lists map[string]listing
}

// A models listing as an extension answered it, and when
type listing struct {
	models []*protocolv1.ProviderModel
	at     time.Time
}

func Register(registry *provider.Registry, wires *transport.Registry, catalog *models.Registry, accounts *credentials.Registry,
	counted *tokenizers.Registry, kinds *extensions.Registry, checks *doctor.Registry, measures *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "model provider", Spec: &protocolv1.ModelProvider{}, Grant: "provider",
		Trust: "Is a model provider: sees every request sent to it, with the session's messages, the tools offered and the key of its accounts."}}})
	p := &providers{host: kinds.Host(), kinds: registry, measures: measures, lists: map[string]listing{}}
	registry.Register(p)
	wires.Register(p)
	catalog.Register(p)
	accounts.Register(p)
	counted.Register(p)
	checks.Register(p)
	measures.Register(p)
}

func (p *providers) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.provider", Title: "Model providers of extensions", Area: doctor.AreaModels, Order: 15,
		Run: p.check}}
}

// Each provider of the profile whose kind no plugin of icebath gives: one an extension of the profile brings and can run is good; one
// whose extension stopped too often, or whose kind no extension brings any more, takes no request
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
				out = append(out, doctor.Finding{Status: doctor.Fail, Text: instance.Label() + " takes no request, as the extension " + title +
					" that carries it stopped", Detail: doctor.Said(held), Key: "stopped:" + instance.ID,
					Fix: "Read its log in /extensions, then start it again there or let the doctor do it.",
					Repair: func(context.Context) (string, error) {
						return "Started " + title + " again", p.host.Restart(cfg, o.extension.Name)
					}})
				continue
			}
			out = append(out, doctor.Finding{Status: doctor.Good, Text: instance.Label() + " comes from the extension " + title,
				Key: "from:" + instance.ID})
		case !instance.Known:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: instance.Label() + " is of the kind " + instance.Spec.Name + ", which " +
				"no plugin of icebath and no extension of this profile that is on brings", Key: "unknown:" + instance.ID,
				Fix: "Turn on the extension that brings it in /extensions, or remove the provider in /providers."})
		}
	}
	return out, nil
}

// Why the extension of the profile is not started again when it is needed, nil when it is
func (p *providers) held(profile, extension string) error {
	for _, guest := range p.host.Known(profile) {
		if guest.Extension().Name == extension {
			return guest.Held()
		}
	}
	return nil
}

// One kind an extension registered, with the extension and the name the kind goes by
type offer struct {
	extension *extensions.Extension
	profile   string
	key       string
	spec      *protocolv1.ModelProvider
	name      string
}

// Kinds the extensions the host made for the profile registered, running or stopped, in the order of their extensions' names: a name once,
// and only a name a setting's key can hold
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

// The kind of the name as the profile's extensions register it, otherwise as those of any other profile do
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

// No kind is fixed, every one comes and goes with its extension
func (*providers) Specs() []provider.Spec { return nil }

// Kinds the extensions of every profile the host made guests for registered, the profile in use first. With none made yet the extensions
// of the profile in use are started behind the caller, so the next look finds their kinds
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

// Request format of a kind: the wire it names when icebath has one by that name, otherwise the extension's own
func format(spec *protocolv1.ModelProvider) provider.APIMode {
	switch mode := provider.APIMode(strings.TrimSpace(spec.GetWire())); mode {
	case provider.ModeChatCompletions, provider.ModeAnthropicMessages, provider.ModeCodexResponses, provider.ModeGeminiNative,
		provider.ModeBedrockConverse:
		return mode
	}
	return wire
}

// The kind as the provider host lists it
func (p *providers) spec(o offer) provider.Spec {
	spec, title := o.spec, o.extension.Title()
	out := provider.Spec{Name: o.name, DisplayName: cmp.Or(spec.GetTitle(), o.name), Description: cmp.Or(spec.GetAbout(), "From the extension "+title),
		SignupURL: spec.GetSite(), Aliases: spec.GetAliases(), BaseURL: spec.GetBaseUrl(), BaseURLEnv: spec.GetBaseUrlEnv(),
		ModelsURL: spec.GetModelsUrl(), Mode: format(spec), Auth: provider.AuthAPIKey, KeyEnv: spec.GetKeyEnv(),
		DefaultModel: spec.GetDefaultModel(), FallbackModels: spec.GetFallbackModels(), Headers: spec.GetHeaders(), Local: spec.GetLocal(),
		Aggregator: spec.GetAggregator(), Vision: spec.GetVision(), OmitTemperature: spec.GetOmitTemperature(),
		DefaultMaxTokens: int(spec.GetDefaultMaxTokens()), ListsContext: spec.GetLists(),
		ModelAliases: spec.GetModelAliases(), ReservedTools: spec.GetReservedTools(), ShortToolIDs: spec.GetShortToolIds()}
	switch strings.TrimSpace(spec.GetAuth()) {
	case keyless:
		out.Auth = provider.AuthNone
	case signed:
		out.Auth, out.SignIn = provider.AuthOAuth, true
	}
	curated := map[string]*protocolv1.ProviderModel{}
	for _, model := range spec.GetModels() {
		if model.GetId() == "" {
			continue
		}
		curated[model.GetId()] = model
		out.StaticModels = append(out.StaticModels, model.GetId())
		if price := priced(model.GetPrice()); price != nil {
			if out.Prices == nil {
				out.Prices = map[string]provider.Price{}
			}
			out.Prices[model.GetId()] = *price
		}
	}
	if len(curated) > 0 {
		out.ContextLength = func(model, _ string) int { return int(curated[model].GetContext()) }
		out.Efforts = func(_ context.Context, model string) ([]string, bool) {
			found, ok := curated[model]
			return found.GetEfforts(), ok
		}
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

// Price as the provider host keeps it, nil for none known
func priced(price *protocolv1.ProviderPrice) *provider.Price {
	if price == nil || price.GetInput() == "" && price.GetOutput() == "" && price.GetRequest() == "" {
		return nil
	}
	return &provider.Price{Input: price.GetInput(), Output: price.GetOutput(), CacheRead: price.GetCacheRead(), CacheWrite: price.GetCacheWrite(),
		Request: price.GetRequest()}
}

// Value of JSON as the protocol carries an object, an empty one for what is none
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

// Settings a request is asked under: the session's, otherwise those of the profile in use
func (p *providers) settings(cfg *config.Config) *config.Config {
	if cfg != nil {
		return cfg
	}
	return p.host.Config("")
}

// Asks the kind's extension one thing for a profile, its code started again when it stopped, the context of none one that ends with the
// limit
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
	return guest.Call(ctx, kind, o.key, request, result, limit)
}

// A failure of the extension's code as the failure of a request the transports take: the provider's own words when it said why, otherwise a
// failure of the provider's own, which retries and fallbacks take as they take a server's
func (p *providers) failed(route provider.Route, model string, err error) error {
	if failure, ok := errors.AsType[*provider.APIError](err); ok {
		return failure
	}
	return &provider.APIError{Provider: cmp.Or(route.Provider, route.Spec), Model: model, Kind: provider.ErrServer, Own: true,
		Message: "The extension handling " + cmp.Or(route.Provider, route.Spec) + " requests failed: " + err.Error(), Err: err}
}

func (p *providers) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{wire: func(route provider.Route) (provider.Client, error) {
		return &client{of: p, route: route}, nil
	}}
}

// Client of a route whose extension carries each request itself
type client struct {
	of    *providers
	route provider.Route
}

func (c *client) Route() provider.Route { return c.route }

// The kind of the route as the request's profile has it, said in words as the request's failure when it has none
func (c *client) offer(cfg *config.Config) (offer, error) {
	o, ok := c.of.find(cfg.Profile(), c.route.Spec)
	if !ok {
		return offer{}, &provider.APIError{Provider: cmp.Or(c.route.Provider, c.route.Spec), Model: c.route.Model, Kind: provider.ErrInvalidRequest,
			Own: true, Message: "No extension of this profile that is on brings the provider " + c.route.Spec + ". Turn it on in /extensions, or " +
				"pick another model with /model."}
	}
	return o, nil
}

// The request as the protocol carries it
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

// Kinds of the events of a stream, by the word the extension says each with
var events = map[string]provider.EventKind{"text": provider.EventTextDelta, "reasoning": provider.EventReasoningDelta,
	"status": provider.EventStatus, "wait": provider.EventWait, "activity": provider.EventActivity, "tool_start": provider.EventToolStart}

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
	if err := guest.Call(ctx, kind, o.key, &protocolv1.ProviderStream{Request: c.carried(request)}, &streaming, startLimit); err != nil {
		return nil, c.of.failed(c.route, request.Model, err)
	}
	handle := streaming.GetHandle()
	// A stream left early tells the extension, so it stops carrying the request
	stop := func() {
		halt, cancel := context.WithTimeout(context.Background(), quick)
		defer cancel()
		guest.Ask(halt, kind, o.key, &protocolv1.ProviderStop{Handle: handle}, nil, quick)
	}
	for {
		var got protocolv1.ProviderEvents
		if err := guest.Call(ctx, kind, o.key, &protocolv1.ProviderNext{Handle: handle}, &got, nextLimit); err != nil {
			if ctx.Err() != nil {
				stop()
				return nil, ctx.Err()
			}
			return nil, c.of.failed(c.route, request.Model, err)
		}
		for _, event := range got.GetEvents() {
			said, ok := events[event.GetKind()]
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

// Failure of a request as the provider said it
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

// The whole reply as the transports take it
func (c *client) response(answered *protocolv1.ProviderResponse) *provider.Response {
	out := &provider.Response{Message: answered.GetMessage(), FinishReason: answered.GetFinishReason(), Model: answered.GetModel()}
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

// Tokens of the request as the extension counts them, for a kind that counts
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

// Models a route of a kind serves as its extension lists them, kept a while. The curated ones of its spec when it lists none
func (p *providers) models(ctx context.Context, cfg *config.Config, route provider.Route, o offer, refresh bool) []*protocolv1.ProviderModel {
	if !o.spec.GetLists() {
		return o.spec.GetModels()
	}
	key := cfg.Profile() + "|" + o.name + "|" + route.BaseURL
	p.mu.Lock()
	kept, ok := p.lists[key]
	p.mu.Unlock()
	if ok && !refresh && time.Since(kept.at) < listed {
		return kept.models
	}
	var list protocolv1.ProviderModelList
	if err := p.call(ctx, cfg, o, &protocolv1.ProviderModels{Route: carriedRoute(route)}, &list, quick); err != nil {
		if ok {
			return kept.models
		}
		return o.spec.GetModels()
	}
	p.mu.Lock()
	p.lists[key] = listing{models: list.GetModels(), at: time.Now()}
	p.mu.Unlock()
	return list.GetModels()
}

// The kind of a route of the profile from an extension, false for a route of another kind
func (p *providers) of(cfg *config.Config, route provider.Route) (offer, bool) {
	if cfg == nil {
		return offer{}, false
	}
	return p.find(cfg.Profile(), route.Spec)
}

func (p *providers) Models(ctx context.Context, cfg *config.Config, route provider.Route) ([]string, bool) {
	o, ok := p.of(cfg, route)
	if !ok {
		return nil, false
	}
	var ids []string
	for _, model := range p.models(ctx, cfg, route, o, false) {
		if model.GetId() != "" {
			ids = append(ids, model.GetId())
		}
	}
	return ids, len(ids) > 0
}

// What the extension says of the route's model, false when it says nothing of it
func (p *providers) model(ctx context.Context, env *models.Env) (*protocolv1.ProviderModel, offer, bool) {
	o, ok := p.of(env.Config, env.Route)
	if !ok {
		return nil, offer{}, false
	}
	for _, model := range p.models(ctx, env.Config, env.Route, o, env.Refresh) {
		if model.GetId() == env.Route.Model {
			return model, o, true
		}
	}
	return nil, o, false
}

func (p *providers) ContextLength(ctx context.Context, env *models.Env) (int, bool) {
	model, _, ok := p.model(ctx, env)
	return int(model.GetContext()), ok && model.GetContext() > 0
}

func (p *providers) StartShare(ctx context.Context, env *models.Env) (provider.StartShare, bool) {
	model, _, ok := p.model(ctx, env)
	return provider.StartShare{Share: model.GetStartShare(), Floor: model.GetStartFloor()}, ok && model.GetStartShare() > 0
}

func (p *providers) Prices(ctx context.Context, env *models.Env) (map[string]provider.Price, bool) {
	o, ok := p.of(env.Config, env.Route)
	if !ok {
		return nil, false
	}
	out := map[string]provider.Price{}
	for _, model := range p.models(ctx, env.Config, env.Route, o, env.Refresh) {
		if price := priced(model.GetPrice()); price != nil {
			out[model.GetId()] = *price
		}
	}
	return out, len(out) > 0
}

func (p *providers) Thinking(ctx context.Context, env *models.Env) (provider.Thinking, bool) {
	model, _, ok := p.model(ctx, env)
	if !ok {
		return provider.Thinking{}, false
	}
	return provider.Thinking{Takes: len(model.GetEfforts()) > 0, Efforts: model.GetEfforts(), Known: true}, true
}

func (p *providers) VisionModel(ctx context.Context, env *models.Env) (string, bool) {
	o, ok := p.of(env.Config, env.Route)
	if !ok {
		return "", false
	}
	for _, model := range p.models(ctx, env.Config, env.Route, o, env.Refresh) {
		if model.GetVision() {
			return model.GetId(), true
		}
	}
	return "", false
}

// Credential of an account of a kind of an extension: none needed for a kind that takes none, otherwise the key the account keeps, one a
// sign-in gave among them, otherwise the first variable of the kind's that is set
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

// Ways a chat is framed for a tokenizer, by the word a spec says each with
var framings = map[string]tokenizers.Chat{"template": tokenizers.Template, "openai": tokenizers.OpenAI, "plain": tokenizers.Plain}

func (p *providers) Tokenizers(_ context.Context, cfg *config.Config, route provider.Route) []tokenizers.Source {
	o, ok := p.of(cfg, route)
	if !ok {
		return nil
	}
	// A tokenizer of the model before one of every model, as the most exact counts first
	var own, every []tokenizers.Source
	for _, tokenizer := range o.spec.GetTokenizers() {
		model := tokenizer.GetModel()
		if model != "" && model != route.Model {
			continue
		}
		source := tokenizers.Source{Encoding: tokenizer.GetEncoding(), Repo: tokenizer.GetRepo(), Revision: tokenizer.GetRevision(),
			Chat: framings[strings.ToLower(strings.TrimSpace(tokenizer.GetChat()))]}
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

// Tells monitoring how one request an extension carried went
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
	return []monitoring.Happening{{Name: requested, About: "A request a model provider of an extension carried", Severity: monitoring.Info,
		Labels: []monitoring.Label{{Name: "outcome", Values: []string{"ok", "failed"}}}, Values: []string{"duration"}}}
}

func (*providers) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "outcome", Values: []string{"ok", "failed"}}}
	return []monitoring.Metric{
		{Name: "icebath.extensions.provider.requests", About: "Requests the model providers of extensions carried", Unit: "{request}",
			Kind: monitoring.Counter, Labels: labels, From: requested},
		{Name: "icebath.extensions.provider.request.duration", About: "How long a request a model provider of an extension carried took",
			Unit: "s", Kind: monitoring.Histogram, Labels: labels, From: requested, Value: "duration"},
	}
}
