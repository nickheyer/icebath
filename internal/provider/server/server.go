package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// origins maps internal credential origins to proto Origin values, and command-minted keys count as saved.
var origins = sync.OnceValue(func() map[credentials.Origin]providerv1.Origin {
	return map[credentials.Origin]providerv1.Origin{
		credentials.Saved:       providerv1.Origin_ORIGIN_SAVED,
		credentials.Environment: providerv1.Origin_ORIGIN_ENVIRONMENT,
		credentials.External:    providerv1.Origin_ORIGIN_EXTERNAL,
		credentials.Unneeded:    providerv1.Origin_ORIGIN_UNNEEDED,
		credentials.Command:     providerv1.Origin_ORIGIN_SAVED,
	}
})

type service struct {
	// Legacy per-kind model list RPCs return Unimplemented until removed from the proto.
	providerv1connect.UnimplementedProviderServiceHandler
	config      *config.Config
	providers   *provider.Provider
	transports  *transport.Transport
	credentials *credentials.Credentials
	models      *models.Models
	// Cached host credential detection results and in-flight detection channels keyed by profile and spec.
	mu      sync.Mutex
	found   map[string]finding
	looking map[string]chan struct{}
	// Active server-side sign-in flows keyed by flow ID.
	signInMu sync.Mutex
	flows    map[string]*signInFlow
	// Answers of the requests that carried a request ID, one store per call, each kept by the profile and what the request names
	added          server.Receipts[*providerv1.AddResponse]
	removed        server.Receipts[*providerv1.RemoveResponse]
	renamed        server.Receipts[*providerv1.RenameResponse]
	addressed      server.Receipts[*providerv1.SetAddressResponse]
	connected      server.Receipts[*providerv1.ConnectResponse]
	unaccounted    server.Receipts[*providerv1.RemoveAccountResponse]
	renewed        server.Receipts[*providerv1.RenewResponse]
	retitled       server.Receipts[*providerv1.RenameAccountResponse]
	keptKeys       server.Receipts[*providerv1.KeepKeyResponse]
	signedOut      server.Receipts[*providerv1.SignOutResponse]
	moved          server.Receipts[*providerv1.MoveRetiredResponse]
	signIns        server.Receipts[*providerv1.SignInStep]
	answeredSignIn server.Receipts[*providerv1.AnswerSignInResponse]
}

// scoped joins the profile a request acts for and what it names into the scope its request ID is kept under.
func scoped(parts ...string) string {
	return strings.Join(parts, "\x00")
}

// finding caches a detected host credential and its lookup timestamp.
type finding struct {
	credential credentials.Credential
	at         time.Time
}

// following registers a provider.Follower on the provider registry without declaring provider specs.
type following struct{ provider.Follower }

func (following) Specs() []provider.Spec { return nil }

// Register mounts ProviderService on the server and returns the handler.
func Register(host *server.Server, cfg *config.Config, p *provider.Provider, t *transport.Transport, c *credentials.Credentials,
	m *models.Models) providerv1connect.ProviderServiceHandler {
	s := &service{config: cfg, providers: p, transports: t, credentials: c, models: m}
	s.guard()
	// Propagate account renames and removals to credential state.
	p.Register(following{c})
	host.Register(s)
	return s
}

func (s *service) Mount(services *connect.Server) {
	providerv1connect.RegisterProviderServiceHandler(services, s)
}

// Guards restricts mutating provider configuration, credential, and sign-in RPCs to user-authorized callers.
func (s *service) Guards() map[string]string {
	return map[string]string{
		providerv1connect.ProviderServiceAllowProcedure:               server.CanLower,
		providerv1connect.ProviderServiceSetPrimaryProcedure:          server.CanLower,
		providerv1connect.ProviderServiceAddProcedure:                 server.CanLower,
		providerv1connect.ProviderServiceRemoveProcedure:              server.CanLower,
		providerv1connect.ProviderServiceRenameProcedure:              server.CanLower,
		providerv1connect.ProviderServiceSetAddressProcedure:          server.CanLower,
		providerv1connect.ProviderServiceConnectProcedure:             server.CanLower,
		providerv1connect.ProviderServiceRemoveAccountProcedure:       server.CanLower,
		providerv1connect.ProviderServiceUseAccountProcedure:          server.CanLower,
		providerv1connect.ProviderServiceSetTurnsProcedure:            server.CanLower,
		providerv1connect.ProviderServiceSetOutsideProcedure:          server.CanLower,
		providerv1connect.ProviderServiceSetOfferedProcedure:          server.CanLower,
		providerv1connect.ProviderServiceSetEnabledProcedure:          server.CanLower,
		providerv1connect.ProviderServiceSetLimitProcedure:            server.CanLower,
		providerv1connect.ProviderServiceRemoveLimitProcedure:         server.CanLower,
		providerv1connect.ProviderServiceMoveAccountProcedure:         server.CanLower,
		providerv1connect.ProviderServiceRenameAccountProcedure:       server.CanLower,
		providerv1connect.ProviderServiceKeepKeyProcedure:             server.CanLower,
		providerv1connect.ProviderServiceSignOutProcedure:             server.CanLower,
		providerv1connect.ProviderServiceMoveRetiredProcedure:         server.CanLower,
		providerv1connect.ProviderServiceSetDefaultModelProcedure:     server.CanLower,
		providerv1connect.ProviderServiceSetModelsProcedure:           server.CanLower,
		providerv1connect.ProviderServiceSetOnExhaustedProcedure:      server.CanLower,
		providerv1connect.ProviderServiceSetModelTimeoutsProcedure:    server.CanLower,
		providerv1connect.ProviderServiceRemoveModelTimeoutsProcedure: server.CanLower,
		providerv1connect.ProviderServiceStartSignInProcedure:         server.CanLower,
		providerv1connect.ProviderServiceAnswerSignInProcedure:        server.CanLower,
		providerv1connect.ProviderServiceCancelSignInProcedure:        server.CanLower,
	}
}

// Close stops active sign-in flows and background credential refreshers on server shutdown.
func (s *service) Close() error {
	s.stopSignIns()
	return s.credentials.Close()
}

// List returns all configured providers in the profile, including disabled providers.
func (s *service) List(ctx context.Context, request *providerv1.ListRequest) (*providerv1.ListResponse, error) {
	live, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	cfg := live.Reading()
	look := s.credentials.Look()
	wired := s.transports.Factories()
	response := &providerv1.ListResponse{}
	var asked []provider.Route
	for _, instance := range s.providers.Every(cfg) {
		message := s.message(cfg, instance, wired, look)
		if instance.Spec.AccountUsage != nil && message.GetReady() {
			if viewed, err := look.View(instance, "", "", nil); err == nil {
				asked = append(asked, viewed.Route)
				if reading := s.models.CachedUsage(cfg, viewed.Route); !models.StaleUsage(reading) {
					message.AccountUsage = reading.Message()
				}
			}
		}
		response.Providers = append(response.Providers, message)
	}
	slices.SortStableFunc(response.Providers, func(a, b *providerv1.Provider) int {
		return cmp.Or(cmp.Compare(a.GetGroup(), b.GetGroup()), strings.Compare(strings.ToLower(a.GetDisplayName()), strings.ToLower(b.GetDisplayName())))
	})
	// Populate primary provider and model for new sessions.
	if providerKey, modelKey, ok := s.providers.Primary(); ok {
		if id := strings.TrimSpace(cfg.GetString(providerKey)); id != "" {
			response.PrimaryProvider, response.PrimaryModel = id, strings.TrimSpace(cfg.GetString(modelKey))
			if instance, known := s.providers.Instance(cfg, id); known && response.PrimaryModel == "" {
				response.PrimaryModel = s.models.DefaultModel(cfg, instance)
			}
		}
	}
	s.models.RefreshUsage(ctx, live, asked)
	return response, nil
}

// holds reports whether a credential supplies an API key, signing function, token, or ACP program.
func holds(credential credentials.Credential) bool {
	return credential.APIKey != "" || credential.Sign != nil || credential.Token != nil || credential.Program
}

// off builds a Disabled error for a disabled provider.
func off(instance provider.Instance) *provider.Disabled {
	return &provider.Disabled{ID: instance.ID, Label: instance.Label()}
}

// message builds a Provider proto, preserving raw ${NAME} settings references for UI round-tripping.
func (s *service) message(cfg *config.Config, instance provider.Instance, wired map[provider.APIMode]provider.Factory,
	look *credentials.Look) *providerv1.Provider {
	spec := instance.Spec
	_, usable := wired[spec.Mode]
	viewed, unready := look.View(instance, "", "", wired)
	using, credential := viewed.Account, sourced(viewed.Account, viewed.Credential)
	standard := s.models.DefaultModel(cfg, instance)
	message := &providerv1.Provider{
		Name:          instance.ID,
		Spec:          spec.Name,
		DisplayName:   instance.Label(),
		Description:   spec.Description,
		SignupUrl:     spec.SignupURL,
		BaseUrl:       shownAddress(instance, credential),
		ApiMode:       string(spec.Mode),
		DefaultModel:  instance.Model.Put(standard),
		Models:        instance.Listed,
		Aliases:       spec.Aliases,
		Local:         spec.Local,
		Aggregator:    spec.Aggregator,
		KeyEnv:        spec.KeyEnvNames(),
		Keyed:         spec.Keyed(),
		Section:       instance.Settings.Prefix(),
		Usable:        instance.Known && usable && cmp.Or(credential.BaseURL, spec.BaseURL) != "",
		Account:       instance.Account,
		Known:         instance.Known,
		Hidden:        !instance.Offered(),
		Usage:         spec.AccountUsage != nil,
		OnExhausted:   instance.Settings.WrittenString(providerconfig.OnExhausted),
		Pinned:        instance.Pinned,
		Rotate:        instance.Rotate,
		Ignored:       cast.ToStringSlice(instance.Settings.Written(providerconfig.Ignored)),
		Ready:         unready == nil,
		Own:           instance.Own,
		SignsIn:       spec.SignIn,
		Disabled:      instance.Disabled,
		ModelTimeouts: modelTimeoutsOf(instance),
	}
	if worded, ok := errors.AsType[*credentials.Unready](unready); ok {
		message.Instead, message.InsteadOf = worded.Instead, worded.Of
	}
	switch {
	case unready != nil:
		message.Why = unready.Error()
	case !holds(credential):
		message.CredentialOrigin, message.Using = providerv1.Origin_ORIGIN_UNNEEDED, using.Name
	default:
		message.CredentialOrigin, message.CredentialSource, message.Using = origins()[credential.Origin], credential.Source, using.Name
	}
	if outside, ok := look.Credential(credentials.Outside(instance)); ok && holds(outside) {
		message.OutsideOrigin, message.OutsideSource = origins()[outside.Origin], outside.Source
		message.OutsideUsed = unready == nil && using.Name == "" && holds(credential)
	}
	for _, name := range instance.Accounts {
		message.Accounts = append(message.Accounts, s.account(instance, name, message.GetUsing(), look))
	}
	// Include accounts borrowed from the default profile along with the lender's selection settings.
	if lender, ok := s.credentials.Lender(instance); ok {
		message.Account, message.Pinned, message.Rotate = lender.Account, lender.Pinned, lender.Rotate
		message.OnExhausted = lender.Settings.WrittenString(providerconfig.OnExhausted)
		for _, name := range lender.Accounts {
			account := s.account(lender, name, message.GetUsing(), look)
			account.FromProfile = lender.Settings.Profile()
			message.Accounts = append(message.Accounts, account)
		}
	}
	message.State, message.Standing = providerState(instance, message, credential, unready)
	message.Group = providerGroup(message)
	message.GroupTitle = providerGroups[message.Group]
	return message
}

// providerGroup returns the group a provider is listed under: turned off, ready, unavailable when it cannot serve requests, and not
// connected otherwise.
func providerGroup(message *providerv1.Provider) providerv1.ProviderGroup {
	switch {
	case message.GetDisabled():
		return providerv1.ProviderGroup_PROVIDER_GROUP_TURNED_OFF
	case message.GetReady():
		return providerv1.ProviderGroup_PROVIDER_GROUP_READY
	case !message.GetUsable():
		return providerv1.ProviderGroup_PROVIDER_GROUP_UNAVAILABLE
	}
	return providerv1.ProviderGroup_PROVIDER_GROUP_NOT_CONNECTED
}

// providerGroups holds the heading of each provider group.
var providerGroups = map[providerv1.ProviderGroup]string{
	providerv1.ProviderGroup_PROVIDER_GROUP_READY:         "Ready to use",
	providerv1.ProviderGroup_PROVIDER_GROUP_NOT_CONNECTED: "Not connected",
	providerv1.ProviderGroup_PROVIDER_GROUP_UNAVAILABLE:   "Unavailable",
	providerv1.ProviderGroup_PROVIDER_GROUP_TURNED_OFF:    "Turned off",
}

// specGroup returns the group a provider kind is offered under: found when a credential for it was found and no provider of it is
// added yet, self-hosted for a kind that runs on the user's hardware, gateways for one that routes to many vendors, online otherwise.
func specGroup(message *providerv1.Spec) providerv1.SpecGroup {
	switch message.GetDetectedOrigin() {
	case providerv1.Origin_ORIGIN_SAVED, providerv1.Origin_ORIGIN_ENVIRONMENT, providerv1.Origin_ORIGIN_EXTERNAL:
		if len(message.GetProviders()) == 0 {
			return providerv1.SpecGroup_SPEC_GROUP_FOUND
		}
	}
	switch {
	case message.GetLocal():
		return providerv1.SpecGroup_SPEC_GROUP_SELF_HOSTED
	case message.GetAggregator():
		return providerv1.SpecGroup_SPEC_GROUP_GATEWAYS
	}
	return providerv1.SpecGroup_SPEC_GROUP_ONLINE
}

// specGroups holds the heading of each provider kind group.
var specGroups = map[providerv1.SpecGroup]string{
	providerv1.SpecGroup_SPEC_GROUP_FOUND:       "Found on the icebath computer",
	providerv1.SpecGroup_SPEC_GROUP_ONLINE:      "Online",
	providerv1.SpecGroup_SPEC_GROUP_GATEWAYS:    "Gateways",
	providerv1.SpecGroup_SPEC_GROUP_SELF_HOSTED: "Self-hosted",
}

// shownAddress returns the effective base URL preserving raw config variable references.
func shownAddress(instance provider.Instance, credential credentials.Credential) string {
	if credential.BaseURL != "" {
		return instance.Address.Put(credential.Address.Put(credential.BaseURL))
	}
	return instance.Address.Put(instance.Spec.BaseURL)
}

// inUse returns the active account name for instance, or empty if unready or external.
func (s *service) inUse(instance provider.Instance, look *credentials.Look) string {
	viewed, err := look.View(instance, "", "", s.transports.Factories())
	if err != nil {
		return ""
	}
	return viewed.Account.Name
}

func (s *service) Specs(ctx context.Context, request *providerv1.SpecsRequest) (*providerv1.SpecsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	wired := s.transports.Factories()
	instances := s.providers.Every(cfg)
	response := &providerv1.SpecsResponse{}
	specs := slices.DeleteFunc(s.providers.Specs(), func(spec provider.Spec) bool { return spec.Hidden })
	found := s.detect(cfg, specs)
	kinds := origins()
	// A kind connects by its sign-ins, or by a key: one with neither has no way to connect.
	connects := map[string]bool{}
	for _, way := range s.ways(ctx, cfg) {
		if way.Run != nil {
			connects[strings.ToLower(way.Spec)] = true
			for extra := range way.For {
				connects[strings.ToLower(extra)] = true
			}
		}
	}
	for i, spec := range specs {
		_, usable := wired[spec.Mode]
		detected := found[i]
		message := &providerv1.Spec{
			Name:           spec.Name,
			DisplayName:    spec.Label(),
			Description:    spec.Description,
			SignupUrl:      spec.SignupURL,
			ApiMode:        string(spec.Mode),
			Local:          spec.Local,
			Aggregator:     spec.Aggregator,
			Usable:         usable,
			DetectedOrigin: kinds[detected.Origin],
			DetectedSource: detected.Source,
			KeyEnv:         spec.KeyEnvNames(),
			Aliases:        spec.Aliases,
			Keyed:          spec.Keyed(),
			SignsIn:        spec.SignIn,
			Own:            spec.Own(),
			NeedsAddress:   spec.BaseURL == "",
		}
		for _, instance := range instances {
			if instance.Spec.Name == spec.Name {
				message.Providers = append(message.Providers, instance.ID)
			}
		}
		message.SkipsCredentials = message.GetDetectedOrigin() != providerv1.Origin_ORIGIN_UNSPECIFIED || spec.Local ||
			!connects[strings.ToLower(spec.Name)]
		message.Group = specGroup(message)
		message.GroupTitle = specGroups[message.Group]
		response.Specs = append(response.Specs, message)
	}
	slices.SortStableFunc(response.Specs, func(a, b *providerv1.Spec) int {
		return cmp.Or(cmp.Compare(a.GetGroup(), b.GetGroup()), strings.Compare(strings.ToLower(a.GetDisplayName()), strings.ToLower(b.GetDisplayName())))
	})
	return response, nil
}

// Timeouts and cache TTL for host credential detection.
const (
	detectWait = 1500 * time.Millisecond
	detectKeep = time.Minute
)

// detect probes host credentials concurrently across specs with caching and in-flight deduplication.
func (s *service) detect(cfg *config.Config, specs []provider.Spec) []credentials.Credential {
	type answer struct {
		at    int
		found credentials.Credential
	}
	out := make([]credentials.Credential, len(specs))
	answers := make(chan answer, len(specs))
	waiting := 0
	s.mu.Lock()
	if s.found == nil {
		s.found, s.looking = map[string]finding{}, map[string]chan struct{}{}
	}
	for key, kept := range s.found {
		if time.Since(kept.at) >= detectKeep {
			delete(s.found, key)
		}
	}
	for i, spec := range specs {
		key := cfg.Profile() + "\x00" + spec.Name
		if kept, ok := s.found[key]; ok {
			out[i] = kept.credential
			continue
		}
		waiting++
		if running, ok := s.looking[key]; ok {
			go func() {
				<-running
				s.mu.Lock()
				found := s.found[key].credential
				s.mu.Unlock()
				answers <- answer{i, found}
			}()
			continue
		}
		done := make(chan struct{})
		s.looking[key] = done
		go func() {
			found, _ := s.credentials.Detect(cfg, spec)
			s.mu.Lock()
			s.found[key] = finding{found, time.Now()}
			delete(s.looking, key)
			s.mu.Unlock()
			close(done)
			answers <- answer{i, found}
		}()
	}
	s.mu.Unlock()
	deadline := time.After(detectWait)
	for range waiting {
		select {
		case a := <-answers:
			out[a.at] = a.found
		case <-deadline:
			return out
		}
	}
	return out
}

func (s *service) instance(ctx context.Context, profile, name string) (provider.Instance, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return provider.Instance{}, err
	}
	instance, ok := s.providers.Instance(cfg, name)
	if !ok {
		return instance, connect.NewError(connect.CodeNotFound, "Profile "+cfg.Profile()+" has no provider named "+name+".")
	}
	return instance, nil
}

// holder resolves the requested provider and the owning provider for account mutations (borrowing from default if needed).
func (s *service) holder(ctx context.Context, profile, name string) (asked, owner provider.Instance, cfg *config.Config, err error) {
	asked, err = s.instance(ctx, profile, name)
	if err != nil {
		return asked, asked, nil, err
	}
	owner = asked
	if lender, ok := s.credentials.Lender(asked); ok {
		owner = lender
	}
	return asked, owner, owner.Settings.Config(), nil
}

// lentFrom returns the source profile name when accounts are borrowed from another profile.
func lentFrom(asked, owner provider.Instance) string {
	if from := owner.Settings.Profile(); from != "" && from != asked.Settings.Profile() {
		return from
	}
	return ""
}

// lentOf formats a profile suffix for borrowed account descriptions.
func lentOf(asked, owner provider.Instance) string {
	if from := lentFrom(asked, owner); from != "" {
		return " in profile " + from
	}
	return ""
}

// shown builds an Account proto annotated with its source profile when borrowed.
func (s *service) shown(asked, owner provider.Instance, name string, look *credentials.Look) *providerv1.Account {
	message := s.account(owner, name, s.inUse(asked, look), look)
	message.FromProfile = lentFrom(asked, owner)
	return message
}

// Models returns available models, metadata, pricing, and account rate-limit windows for a provider.
func (s *service) Models(ctx context.Context, request *providerv1.ModelsRequest) (*providerv1.ModelsResponse, error) {
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	if instance.Disabled {
		return &providerv1.ModelsResponse{Unlisted: off(instance).Error()}, nil
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if _, err := s.credentials.View(instance, "", "", s.transports.Factories()); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	// Build a full route so expired tokens are refreshed before querying the provider.
	route, err := s.credentials.Route(ctx, instance, "", nil)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	// Cached requests return cached data immediately and warm stale catalogs in the background.
	var catalog models.Catalog
	kept := true
	if request.GetCached() {
		catalog, kept = s.models.CachedCatalog(cfg, route)
		s.models.Warm(ctx, cfg, []provider.Route{route})
	} else {
		catalog = s.models.Catalog(ctx, cfg, route, request.GetRefresh())
	}
	// Read model metadata from a consistent config snapshot.
	cfg = cfg.Reading()
	listed := len(catalog.IDs) > 0
	catalog = catalog.Searched(request.GetQuery())
	response := &providerv1.ModelsResponse{Models: catalog.IDs, Fallback: catalog.StandIn || !kept}
	switch {
	case catalog.Unlisted != nil:
		response.Unlisted = catalog.Unlisted.Reason(instance.Label())
	case !listed && kept:
		response.Unlisted = instance.Label() + " has no readable model list."
	}
	for _, row := range catalog.Rows {
		response.Details = append(response.Details, s.detail(cfg, route, row))
	}
	// Attach active rate-limit windows so the model picker can display cooldown times.
	limits := s.credentials.Limits(instance, catalog.IDs)
	if !limits.Account.IsZero() {
		response.AccountLimitedUntil = timestamppb.New(limits.Account)
	}
	for _, detail := range response.Details {
		if cooldown, ok := limits.Models[detail.GetId()]; ok {
			until := cooldown.Until
			if !cooldown.Resets.IsZero() {
				until = cooldown.Resets
			}
			detail.LimitedUntil = timestamppb.New(until)
		}
	}
	return response, nil
}

// detail builds a Model proto with context window, output limit, capabilities, and pricing.
func (s *service) detail(cfg *config.Config, route provider.Route, row models.CatalogRow) *providerv1.Model {
	facts := row.Facts
	detail := &providerv1.Model{Id: facts.ID, Note: row.Note, Context: int64(facts.Window), MaxOutput: int64(facts.MaxOutput),
		Abilities: models.Abilities(facts), Title: facts.Title, Canonical: facts.Canonical, Description: facts.About, Trains: facts.Trains,
		Deprecated: facts.Deprecated}
	if reasoning := facts.Reasoning; reasoning.Known {
		detail.Reasoning = new(reasoning.Takes)
		fields := provider.ReasoningFieldsOf(route.Mode)
		detail.Efforts = facts.EffortsFor(fields.Effort)
		detail.MandatoryReasoning = !facts.TurnsOff(fields)
		// A model that reasons and names no efforts of its own offers the standard ones, without "none" when its reasoning cannot be
		// turned off, so a picker never falls back to a list of its own.
		if len(detail.Efforts) == 0 && reasoning.Takes {
			detail.Efforts = slices.DeleteFunc(slices.Clone(provider.Efforts), func(effort string) bool {
				return effort == "none" && detail.MandatoryReasoning
			})
		}
	}
	// Speeds come from the listing's modes alone (relayed routes carry none), so a picker never offers a tier the provider only might take.
	for _, tier := range facts.Tiers() {
		if !facts.TierRefused(route.Mode, tier) {
			detail.Speeds = append(detail.Speeds, provider.TierWord(tier))
		}
	}
	model := route
	model.Model = facts.ID
	if price, ok := s.models.ShownPrice(cfg, model); ok {
		detail.InputPrice, detail.OutputPrice, detail.CacheReadPrice = price.Input, price.Output, price.CacheRead
	}
	return detail
}

// Usage returns current account usage limits, falling back to a fresh cached reading if live fetch fails.
func (s *service) Usage(ctx context.Context, request *providerv1.UsageRequest) (*providerv1.UsageResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := request.GetProvider()
	if name == "" {
		for _, instance := range s.providers.Instances(cfg) {
			if instance.Spec.AccountUsage == nil {
				continue
			}
			if _, err := s.credentials.View(instance, "", "", nil); err == nil {
				name = instance.ID
				break
			}
		}
		if name == "" {
			return nil, connect.NewError(connect.CodeNotFound, "No connected provider in profile "+cfg.Profile()+" reports remaining usage.")
		}
	}
	instance, err := s.instance(ctx, request.GetProfile(), name)
	if err != nil {
		return nil, err
	}
	if instance.Spec.AccountUsage == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, instance.Label()+" does not report account usage.")
	}
	if instance.Disabled {
		return &providerv1.UsageResponse{}, nil
	}
	route, err := s.credentials.Route(ctx, instance, "", nil)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	reading := s.models.Usage(ctx, cfg, route)
	if reading == nil {
		if kept := s.models.CachedUsage(cfg, route); kept.Available() && !models.StaleUsage(kept) {
			reading = kept
		}
	}
	if reading == nil {
		return &providerv1.UsageResponse{}, nil
	}
	return &providerv1.UsageResponse{Usage: reading.Message()}, nil
}

// Add adds a provider of a kind. A request whose request ID an earlier one of the profile carried gets that one's answer without a second
// provider.
func (s *service) Add(ctx context.Context, request *providerv1.AddRequest) (*providerv1.AddResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.added.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*providerv1.AddResponse, error) {
		instance, err := s.providers.Add(cfg, request.GetSpec(), request.GetName(), request.GetTitle(), request.GetBaseUrl())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		return &providerv1.AddResponse{Provider: s.message(cfg, instance, s.transports.Factories(), s.credentials.Look())}, nil
	})
}

// Remove deletes a provider. A request whose request ID an earlier one carried gets that one's answer instead of finding the provider
// gone, and a removal that began finishes when its caller leaves.
func (s *service) Remove(ctx context.Context, request *providerv1.RemoveRequest) (*providerv1.RemoveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), strings.ToLower(strings.TrimSpace(request.GetProvider())))
	return s.removed.Once(ctx, scope, request.GetRequestId(), func() (*providerv1.RemoveResponse, error) {
		instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
		if err != nil {
			return nil, err
		}
		removed, err := s.remove(context.WithoutCancel(ctx), cfg, instance.ID)
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return &providerv1.RemoveResponse{Cleared: removed.Variables, Named: removed.Named,
			Said: said("Removed "+instance.Label()+".", removed)}, nil
	})
}

// remove deletes the provider and clears its cached model lists.
func (s *service) remove(ctx context.Context, cfg *config.Config, id string) (provider.Removed, error) {
	removed, err := s.providers.Remove(ctx, cfg, id)
	if _, kept := s.providers.Instance(cfg, id); !kept {
		if forgot := s.models.Forget(cfg, id); forgot != nil {
			log.Warn().Str("provider", id).Err(forgot).Msg("Failed to clear cached model lists for removed provider")
		}
	}
	return removed, err
}

// said formats a removal summary including cleared env vars and updated references.
func said(done string, removed provider.Removed, after ...string) string {
	if len(removed.Variables) > 0 {
		done = strings.TrimSuffix(done, ".") + " and cleared " + strs.And(removed.Variables) + " from your keys file."
	}
	parts := append([]string{done}, after...)
	if cleared := provider.Cleared(removed.Named); cleared != "" {
		parts = append(parts, cleared)
	}
	return strings.Join(parts, " ")
}

// Rename renames a provider and moves its key. A request whose request ID an earlier one carried gets that one's answer instead of
// finding the provider gone from its old key, and a rename that began finishes when its caller leaves.
func (s *service) Rename(ctx context.Context, request *providerv1.RenameRequest) (*providerv1.RenameResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), strings.ToLower(strings.TrimSpace(request.GetProvider())))
	return s.renamed.Once(ctx, scope, request.GetRequestId(), func() (*providerv1.RenameResponse, error) {
		instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
		if err != nil {
			return nil, err
		}
		to, err := s.providers.Rename(context.WithoutCancel(ctx), cfg, instance.ID, request.GetTitle())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		renamed, err := s.instance(ctx, request.GetProfile(), to)
		if err != nil {
			return nil, err
		}
		return &providerv1.RenameResponse{Provider: s.message(cfg, renamed, s.transports.Factories(), s.credentials.Look())}, nil
	})
}

// SetAddress updates a provider's base URL, requiring a key when moving to a new origin with bound credentials. A request whose request
// ID an earlier one carried gets that one's answer without saving its key to a second new account, and a change that began finishes
// when its caller leaves.
func (s *service) SetAddress(ctx context.Context, request *providerv1.SetAddressRequest) (*providerv1.SetAddressResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), strings.ToLower(strings.TrimSpace(request.GetProvider())))
	return s.addressed.Once(ctx, scope, request.GetRequestId(), func() (*providerv1.SetAddressResponse, error) {
		instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
		if err != nil {
			return nil, err
		}
		done, err := s.providers.SetAddress(context.WithoutCancel(ctx), cfg, instance.ID, request.GetAddress(), request.Key)
		if moved, ok := errors.AsType[*provider.Moved](err); ok {
			return &providerv1.SetAddressResponse{Provider: s.message(cfg, instance, s.transports.Factories(), s.credentials.Look()),
				Said: moved.Error(), NeedsKey: true, From: moved.From, To: moved.To}, nil
		}
		if err != nil {
			if _, locked := errors.AsType[*config.LockedError](err); locked {
				return nil, refusal(err)
			}
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		after, ok := s.providers.Instance(cfg, instance.ID)
		if !ok {
			return nil, connect.NewError(connect.CodeInternal, "Address saved, but failed to reload "+instance.Label()+".")
		}
		return &providerv1.SetAddressResponse{Provider: s.message(cfg, after, s.transports.Factories(), s.credentials.Look()),
			Said: readdressed(cfg, instance, after, request.Key, done)}, nil
	})
}

// readdressed formats a user-facing summary of an address change.
func readdressed(cfg *config.Config, before, after provider.Instance, key *string, done provider.Readdressed) string {
	label := after.Label()
	address := after.Address.Put(after.Spec.BaseURL)
	said := []string{label + " sends requests to " + address + "."}
	if _, setting, ok := cfg.Setting(after.Settings.Key(providerconfig.BaseURL)); ok {
		if source, variable := cfg.Source(setting); source == config.FromEnvironment {
			said = []string{"Address saved, but " + variable + " overrides it for " + label + ", so requests still go to " + address + "."}
		}
	}
	if len(done.Dropped) > 0 {
		said = append(said, "Removed credentials for "+before.Address.Put(before.Spec.BaseURL)+": "+strs.And(done.Dropped)+".")
	}
	if len(done.Variables) > 0 {
		said = append(said, "Cleared "+strs.And(done.Variables)+" from your keys file.")
	}
	if len(done.Accounts) > 0 {
		titles := make([]string, len(done.Accounts))
		for i, name := range done.Accounts {
			titles[i] = before.AccountTitle(name)
		}
		line := "Removed account " + titles[0] + ", which did not have any other credentials."
		if len(titles) > 1 {
			line = "Removed accounts " + strs.And(titles) + ", which did not have any other credentials."
		}
		switch {
		case len(done.Named) == 0:
		case len(titles) == 1:
			line += " " + provider.Cleared(done.Named)
		default:
			line += " They were cleared from " + strs.And(done.Named) + "."
		}
		said = append(said, line)
	}
	switch {
	case key == nil:
	case strings.TrimSpace(*key) != "":
		taker := before.Account
		for _, name := range after.Accounts {
			if !slices.Contains(before.Accounts, name) {
				taker = name
			}
		}
		if taker != "" {
			said = append(said, "Saved the new key to account "+after.AccountTitle(taker)+".")
		}
	case len(done.Dropped) > 0:
		said = append(said, label+" has no key for "+address+". Add a key in /providers if required by the server.")
	}
	return strings.Join(said, " ")
}

// SetEnabled enables or disables a provider while preserving its settings and accounts.
func (s *service) SetEnabled(ctx context.Context, request *providerv1.SetEnabledRequest) (*providerv1.SetEnabledResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	label, on := instance.Label(), request.GetOn()
	var said []string
	switch {
	case instance.Disabled != on && on:
		return &providerv1.SetEnabledResponse{Said: label + " is already enabled."}, nil
	case instance.Disabled != on:
		said = []string{label + " is already disabled."}
	default:
		if err := s.providers.SetEnabled(cfg, instance.ID, on); err != nil {
			return nil, refusal(err)
		}
		if on {
			return &providerv1.SetEnabledResponse{Said: label + " is now enabled and available for requests and model lists."}, nil
		}
		said = []string{label + " is disabled. Its settings and accounts are preserved, and requests and model lists will skip it until re-enabled."}
	}
	if note := s.offNote(cfg, instance); note != "" {
		said = append(said, note)
	}
	return &providerv1.SetEnabledResponse{Said: strings.Join(said, " ")}, nil
}

// offNote warns about settings that still reference a disabled provider.
func (s *service) offNote(cfg *config.Config, instance provider.Instance) string {
	var keys, naming []string
	if key, _, ok := s.providers.Primary(); ok && key != "" {
		keys = append(keys, key)
	}
	for _, key := range s.providers.Choices() {
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	for _, key := range keys {
		if !strings.EqualFold(strings.TrimSpace(cfg.GetString(key)), instance.ID) {
			continue
		}
		phrase := key
		if section, setting, ok := cfg.Setting(key); ok {
			phrase = setting.Title + " of " + section.Title
		}
		naming = append(naming, phrase)
	}
	switch len(naming) {
	case 0:
		return ""
	case 1:
		return naming[0] + " still references " + instance.Label() + ". Pick another provider there, or run /model for new sessions."
	}
	return strs.And(naming) + " still reference " + instance.Label() + ". Pick another provider there, or run /model for new sessions."
}

// SetPrimary sets the default provider and model for new sessions after validating model guards.
func (s *service) SetPrimary(ctx context.Context, request *providerv1.SetPrimaryRequest) (*providerv1.SetPrimaryResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	providerKey, modelKey, ok := s.providers.Primary()
	if !ok || providerKey == "" || modelKey == "" {
		return nil, connect.NewError(connect.CodeUnimplemented, "No plugin stores the default model for new sessions, so the selection cannot be saved.")
	}
	if instance.Disabled {
		return nil, connect.NewError(connect.CodeFailedPrecondition, off(instance).Error())
	}
	model, err := s.listedModel(ctx, cfg, instance, strings.TrimSpace(request.GetModel()))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	// Evaluate guards against the same route used during confirmation.
	viewed, _ := s.credentials.View(instance, model, "", nil)
	g := s.models.Guards(ctx, cfg, models.Pick{Route: viewed.Route})
	noted := ""
	switch {
	case len(g.Warnings) == 0:
	case len(g.Never()) > 0:
		s.models.Answered(g, models.AnsweredRefused)
		return nil, connect.NewError(connect.CodeFailedPrecondition, g.Refusal(g.Never(), false))
	case !g.Confirmed(request.GetToken()):
		s.models.Answered(g, models.AnsweredRefused)
		return nil, connect.NewError(connect.CodeFailedPrecondition, g.Refusal(g.Warnings, true))
	default:
		s.models.Answered(g, models.AnsweredOnce)
		if err := s.models.Allow(cfg, g); err != nil {
			return nil, refusal(err)
		}
		noted = " icebath will not prompt about " + model + " again because it is the profile default."
	}
	values := map[string]any{providerKey: instance.ID, modelKey: model}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if err := cfg.Refused(key, values[key]); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
	}
	if err := cfg.SetAll(values); err != nil {
		return nil, refusal(err)
	}
	return &providerv1.SetPrimaryResponse{Said: "New sessions will start on " + model + " via " + instance.Label() + "." + noted}, nil
}

// SignOut signs out of a provider's active account or all accounts, noting borrowed default-profile accounts if applicable. A request
// whose request ID an earlier one carried gets that one's answer without signing out of the next account, and a sign-out that began
// finishes when its caller leaves.
func (s *service) SignOut(ctx context.Context, request *providerv1.SignOutRequest) (*providerv1.SignOutResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), strings.ToLower(strings.TrimSpace(request.GetProvider())), strconv.FormatBool(request.GetAll()))
	return s.signedOut.Once(ctx, scope, request.GetRequestId(), func() (*providerv1.SignOutResponse, error) {
		target, found := s.signingOut(cfg, request.GetProvider())
		_, borrowed := s.credentials.Lender(target)
		out, err := s.providers.SignOut(context.WithoutCancel(ctx), cfg, request.GetProvider(), request.GetAll(), s.outside)
		if err != nil {
			return nil, refusal(err)
		}
		if after, ok := s.providers.Instance(cfg, target.ID); found && ok {
			if lender, lends := s.credentials.Lender(after); lends {
				from := lender.Settings.Profile()
				if borrowed {
					out.Said += " " + after.Label() + " still uses accounts from profile " + from + ". Sign out there to remove them."
				} else {
					out.Said += " " + after.Label() + " now uses accounts from profile " + from + " because this profile has no accounts. " +
						"Sign out there to remove them."
				}
			}
		}
		return &providerv1.SignOutResponse{Said: out.Said, Cleared: out.Cleared, Reset_: out.Reset}, nil
	})
}

// signingOut resolves the provider targeted by a sign-out request.
func (s *service) signingOut(cfg *config.Config, name string) (provider.Instance, bool) {
	var names []string
	if name = strings.TrimSpace(name); name != "" {
		names = []string{name}
	} else {
		if key, _, ok := s.providers.Primary(); ok && key != "" {
			names = append(names, cfg.GetString(key))
		}
		for _, key := range s.providers.Choices() {
			names = append(names, cfg.GetString(key))
		}
	}
	every := s.providers.Every(cfg)
	for _, name := range names {
		id := strings.ToLower(strings.TrimSpace(name))
		if id == "" {
			continue
		}
		for _, instance := range every {
			if instance.ID == id {
				return instance, true
			}
		}
		spec, ok := s.providers.Spec(strings.ReplaceAll(id, " ", "-"))
		if !ok {
			continue
		}
		for _, instance := range every {
			if instance.Known && instance.Spec.Name == spec.Name {
				return instance, true
			}
		}
	}
	return provider.Instance{}, false
}

// outside returns the raw source name of an active external credential, or empty if none.
func (s *service) outside(instance provider.Instance) string {
	found, ok := s.credentials.Credential(credentials.Outside(instance))
	if !ok || !holds(found) {
		return ""
	}
	return credentials.SourceName(found.Source)
}

// Connect saves and verifies credentials on a provider account, rolling back on failure. A request that names a kind instead of a
// provider adds a provider of that kind first and takes it away again when the credential cannot be saved. Add hands back the provider
// a kind with an address of its own already has at that address, and that provider is the user's: it is neither reported as added nor
// taken away. A request whose request ID an earlier one carried gets that one's answer without a second account, and a connection that
// began, its check with the provider and its undoing included, finishes when its caller leaves.
func (s *service) Connect(ctx context.Context, request *providerv1.ConnectRequest) (*providerv1.ConnectResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), strings.ToLower(strings.TrimSpace(request.GetProvider())),
		strings.ToLower(strings.TrimSpace(request.GetSpec())))
	return s.connected.Once(ctx, scope, request.GetRequestId(), func() (*providerv1.ConnectResponse, error) {
		return s.connecting(context.WithoutCancel(ctx), cfg, request)
	})
}

// connecting does what Connect is asked for the profile of cfg.
func (s *service) connecting(ctx context.Context, cfg *config.Config, request *providerv1.ConnectRequest) (*providerv1.ConnectResponse,
	error) {
	if strings.TrimSpace(request.GetProvider()) != "" {
		return s.connect(ctx, request, false)
	}
	kind := strings.TrimSpace(request.GetSpec())
	if kind == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the provider to connect, or the kind of provider to add for the account.")
	}
	existed := map[string]bool{}
	for _, instance := range s.providers.Every(cfg) {
		existed[instance.ID] = true
	}
	instance, err := s.providers.Add(cfg, kind, "", "", request.GetBaseUrl())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	added := !existed[instance.ID]
	response, err := s.connect(ctx, &providerv1.ConnectRequest{Profile: cfg.Profile(), Provider: instance.ID, Account: request.GetAccount(),
		Title: request.GetTitle(), Identity: request.GetIdentity(), Fields: request.GetFields()}, false)
	if err != nil {
		if added {
			if _, gone := s.remove(ctx, cfg, instance.ID); gone != nil {
				log.Warn().Str("provider", instance.ID).Err(gone).Msg("Failed to remove the provider Connect added and could not save an account to")
			}
		}
		return nil, err
	}
	response.Added = added
	return response, nil
}

// connect saves an account's credential. signedIn marks a credential that a sign-in on this server just obtained: the provider
// issued it moments ago and it cannot be obtained again without repeating the sign-in, so it is kept when the model list cannot be
// reached to check it, and refused only when the provider itself rejects it.
func (s *service) connect(ctx context.Context, request *providerv1.ConnectRequest, signedIn bool) (*providerv1.ConnectResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	own := cfg
	asked, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	fields := map[string]any{}
	for name, text := range request.GetFields() {
		var value any
		if err := yaml.Unmarshal([]byte(text), &value); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("Cannot parse value for %s: %s.", name,
				strings.TrimPrefix(err.Error(), "yaml: ")))
		}
		fields[name] = value
	}
	instance := asked
	if named := request.GetAccount(); named != "" && !slices.Contains(asked.Accounts, named) {
		if lender, ok := s.credentials.Lender(asked); ok && slices.Contains(lender.Accounts, named) {
			instance, cfg = lender, lender.Settings.Config()
		}
	}
	account := cmp.Or(request.GetAccount(), s.signedAs(instance, request.GetIdentity()))
	existed := account != "" && slices.Contains(instance.Accounts, account)
	before, settings := instance.Settings.Stored(""), instance.Settings
	keys := maps.Clone(cfg.Dotenv())
	name, err := s.providers.Connect(cfg, instance.ID, account, request.GetTitle(), request.GetIdentity(), fields)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	kept, ok := s.providers.Instance(cfg, instance.ID)
	if !ok || !slices.Contains(kept.Accounts, name) {
		return nil, connect.NewError(connect.CodeInternal, "Account saved, but failed to reload it.")
	}
	instance = kept
	if lentFrom(asked, instance) == "" {
		asked = instance
	}
	// Reset cached limits and errors when reconnecting an existing account.
	if existed {
		if _, err := s.credentials.Reset(credentials.Of(instance, name)); err != nil {
			log.Warn().Str("provider", instance.ID).Str("account", name).Err(err).Msg("Failed to clear limits for reconnected account")
		}
	}
	// Roll back provider config and .env keys if validation fails.
	refuse := func(code connect.Code, why string) (*providerv1.ConnectResponse, error) {
		if err := settings.Replace(before); err != nil {
			return nil, err
		}
		if err := restoreKeys(cfg, keys); err != nil {
			return nil, err
		}
		return nil, connect.NewError(code, why)
	}
	// Verify external program credentials exist on the server host.
	look := s.credentials.Look()
	if program, _ := fields[providerconfig.Program].(string); strings.TrimSpace(program) != "" {
		if missing := look.Missing(credentials.Of(instance, name)); missing != "" {
			return refuse(connect.CodeFailedPrecondition, missing)
		}
	}
	// Validate API keys against the provider's model list.
	keyed := fields[providerconfig.APIKeyField] != nil || fields[providerconfig.KeyEnv] != nil || fields[providerconfig.KeyCmd] != nil
	switch {
	case instance.Disabled:
	case keyed:
		if refused := s.keyRefused(ctx, cfg, instance, name, signedIn); refused != "" {
			return refuse(connect.CodePermissionDenied, refused)
		}
	default:
		if route, err := s.through(ctx, instance, name); err == nil {
			s.models.Catalog(ctx, cfg, route, true)
		}
	}
	return &providerv1.ConnectResponse{Account: s.shown(asked, instance, name, look),
		Provider: s.message(own, asked, s.transports.Factories(), s.credentials.Look())}, nil
}

// restoreKeys restores .env variables to their state prior to a rolled-back Connect.
func restoreKeys(cfg *config.Config, before map[string]string) error {
	now := cfg.Dotenv()
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(now)) {
		old, had := before[name]
		switch {
		case !had:
			errs = append(errs, cfg.RestoreEnv(name, "", false))
		case old != now[name]:
			errs = append(errs, cfg.RestoreEnv(name, old, true))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if _, kept := now[name]; !kept {
			errs = append(errs, cfg.RestoreEnv(name, before[name], true))
		}
	}
	return errors.Join(errs...)
}

// keyRefused tests an account's API key against the provider's model list and returns an error reason if rejected.
func (s *service) keyRefused(ctx context.Context, cfg *config.Config, instance provider.Instance, account string, lenient bool) string {
	route, err := s.through(ctx, instance, account)
	if err != nil {
		return strs.Full(err.Error())
	}
	catalog := s.models.Catalog(ctx, cfg, route, true)
	// A lenient check lets a model list that could not be reached pass, and still refuses a key the provider rejected.
	if catalog.Unlisted == nil || !catalog.Unlisted.Refused() || lenient && catalog.Unlisted.Err != nil {
		return ""
	}
	return catalog.Unlisted.Reason(instance.Label())
}

// through builds a route pinned to a single account for credential validation.
func (s *service) through(ctx context.Context, instance provider.Instance, account string) (provider.Route, error) {
	alone := instance
	alone.Accounts, alone.Account, alone.Pinned, alone.Rotate = []string{account}, account, true, false
	route, err := s.credentials.Route(ctx, alone, "", credentials.NewSeat("", map[string]string{instance.ID: account}, nil))
	switch {
	case err != nil:
		return route, err
	case route.Account != account:
		if missing := s.credentials.Missing(credentials.Of(instance, account)); missing != "" {
			return route, errors.New(missing)
		}
		return route, fmt.Errorf("%s cannot send requests with account %s right now.", instance.Label(), instance.AccountTitle(account))
	}
	return route, nil
}

// signedAs finds an existing account with the same identity to update in place.
func (s *service) signedAs(instance provider.Instance, identity string) string {
	if identity = strings.TrimSpace(identity); identity == "" {
		return ""
	}
	for _, name := range instance.Accounts {
		if found, _ := s.credentials.Credential(credentials.Of(instance, name)); strings.EqualFold(found.Identity, identity) {
			return name
		}
	}
	return ""
}

// RemoveAccount deletes an account. A request whose request ID an earlier one carried gets that one's answer instead of finding the
// account gone, and a removal that began finishes when its caller leaves.
func (s *service) RemoveAccount(ctx context.Context, request *providerv1.RemoveAccountRequest) (*providerv1.RemoveAccountResponse, error) {
	live, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(live.Profile(), strings.ToLower(strings.TrimSpace(request.GetProvider())), request.GetAccount())
	return s.unaccounted.Once(ctx, scope, request.GetRequestId(), func() (*providerv1.RemoveAccountResponse, error) {
		asked, owner, cfg, err := s.holder(ctx, request.GetProfile(), request.GetProvider())
		if err != nil {
			return nil, err
		}
		title := owner.AccountTitle(request.GetAccount())
		removed, err := s.providers.RemoveAccount(context.WithoutCancel(ctx), cfg, owner.ID, request.GetAccount())
		if err != nil {
			return nil, connect.NewError(connect.CodeNotFound, err.Error())
		}
		var after []string
		if from := lentFrom(asked, owner); from != "" {
			after = []string{"This account belonged to profile " + from + ", which this profile uses."}
		}
		return &providerv1.RemoveAccountResponse{Cleared: removed.Variables, Named: removed.Named,
			Said: said("Removed account "+title+".", removed, after...)}, nil
	})
}

func (s *service) UseAccount(ctx context.Context, request *providerv1.UseAccountRequest) (*providerv1.UseAccountResponse, error) {
	_, owner, cfg, err := s.holder(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	if err := s.providers.UseAccount(cfg, owner.ID, request.GetAccount()); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &providerv1.UseAccountResponse{}, nil
}

func (s *service) SetTurns(ctx context.Context, request *providerv1.SetTurnsRequest) (*providerv1.SetTurnsResponse, error) {
	asked, owner, cfg, err := s.holder(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	if err := s.providers.SetTurns(cfg, owner.ID, request.GetAccount(), request.GetOn()); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	title := owner.AccountTitle(request.GetAccount()) + lentOf(asked, owner)
	switch {
	case request.GetOn() && owner.Rotate:
		return &providerv1.SetTurnsResponse{Said: title + " is now in rotation."}, nil
	case request.GetOn():
		return &providerv1.SetTurnsResponse{Said: title + " will rotate once " + owner.Label() + " uses rotation."}, nil
	}
	return &providerv1.SetTurnsResponse{Said: title + " is no longer in rotation."}, nil
}

func (s *service) SetOutside(ctx context.Context, request *providerv1.SetOutsideRequest) (*providerv1.SetOutsideResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	// Strip secret-store annotations when resolving the source name.
	source := credentials.SourceName(request.GetSource())
	if _, err := s.providers.SetOutside(cfg, instance.ID, source, request.GetOn()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	what := credentials.Words(credentials.Credential{Origin: credentials.External, Source: source})
	if config.EnvName(source) {
		what = credentials.Words(credentials.Credential{Origin: credentials.Environment, Source: source})
	}
	if request.GetOn() {
		return &providerv1.SetOutsideResponse{Said: instance.Label() + " now uses " + what + "."}, nil
	}
	return &providerv1.SetOutsideResponse{Said: instance.Label() + " no longer uses " + what + "."}, nil
}

func (s *service) SetOffered(ctx context.Context, request *providerv1.SetOfferedRequest) (*providerv1.SetOfferedResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	if err := s.providers.SetOffered(cfg, instance.ID, request.GetOn()); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	if request.GetOn() {
		return &providerv1.SetOfferedResponse{Said: instance.Label() + " is now shown in the model picker."}, nil
	}
	return &providerv1.SetOfferedResponse{Said: instance.Label() + " is now hidden from the model picker."}, nil
}

// SetDefaultModel updates or clears a provider's default model and returns the updated provider.
func (s *service) SetDefaultModel(ctx context.Context, request *providerv1.SetDefaultModelRequest) (*providerv1.SetDefaultModelResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	model := strings.TrimSpace(request.GetModel())
	if model == "" {
		if err := instance.Settings.Set(providerconfig.DefaultModel, nil); err != nil {
			return nil, refusal(err)
		}
	} else {
		listed, err := s.listedModel(ctx, cfg, instance, model)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		if err := instance.Settings.Set(providerconfig.DefaultModel, listed); err != nil {
			return nil, refusal(err)
		}
	}
	after, ok := s.providers.Instance(cfg, instance.ID)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "Default model saved, but failed to reload "+instance.Label()+".")
	}
	return &providerv1.SetDefaultModelResponse{Provider: s.message(cfg, after, s.transports.Factories(), s.credentials.Look())}, nil
}

// SetModels updates a provider's selected model list and returns the updated provider.
func (s *service) SetModels(ctx context.Context, request *providerv1.SetModelsRequest) (*providerv1.SetModelsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	var chosen []string
	none := false
	// pick adds model to the list, checked against the provider's model list when checked is set.
	pick := func(raw string, checked bool) error {
		model := strings.TrimSpace(raw)
		switch {
		case model == "" || slices.Contains(chosen, model):
			return nil
		case model == providerconfig.NoModels:
			none = true
			return nil
		case checked:
			listed, err := s.listedModel(ctx, cfg, instance, model)
			if err != nil {
				return connect.NewError(connect.CodeInvalidArgument, err.Error())
			}
			model = listed
		}
		if !slices.Contains(chosen, model) {
			chosen = append(chosen, model)
		}
		return nil
	}
	if len(request.GetAdd()) > 0 || len(request.GetRemove()) > 0 {
		// Single models go on or off the list as it stands, which keeps its other models as written, unchecked.
		dropped := func(model string) bool {
			return slices.ContainsFunc(request.GetRemove(), func(gone string) bool { return strings.EqualFold(strings.TrimSpace(gone), model) })
		}
		for _, have := range cast.ToStringSlice(instance.Settings.Written(providerconfig.Models)) {
			if have = strings.TrimSpace(have); !dropped(have) {
				if err := pick(have, false); err != nil {
					return nil, err
				}
			}
		}
		for _, model := range request.GetAdd() {
			if err := pick(model, true); err != nil {
				return nil, err
			}
		}
	} else {
		for _, model := range request.GetModels() {
			if err := pick(model, true); err != nil {
				return nil, err
			}
		}
	}
	if none {
		chosen = append([]string{providerconfig.NoModels}, chosen...)
	}
	var value any
	if len(chosen) > 0 {
		value = chosen
	}
	if err := instance.Settings.Set(providerconfig.Models, value); err != nil {
		return nil, refusal(err)
	}
	after, ok := s.providers.Instance(cfg, instance.ID)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "Models saved, but failed to reload "+instance.Label()+".")
	}
	return &providerv1.SetModelsResponse{Provider: s.message(cfg, after, s.transports.Factories(), s.credentials.Look())}, nil
}

// SetOnExhausted updates a provider's account-exhaustion policy ("fail", "rotate", or empty to reset) and returns the updated provider.
func (s *service) SetOnExhausted(ctx context.Context, request *providerv1.SetOnExhaustedRequest) (*providerv1.SetOnExhaustedResponse, error) {
	asked, owner, _, err := s.holder(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(request.GetPolicy())
	var value any
	if raw != "" {
		expanded, _ := owner.Settings.Config().Expanded(raw).(string)
		policy := strings.ToLower(strings.TrimSpace(expanded))
		if policy != providerconfig.Fail && policy != providerconfig.Rotate {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("On-exhausted policy must be %s or %s, not %q.",
				providerconfig.Fail, providerconfig.Rotate, raw))
		}
		if config.Referencing(raw) {
			value = raw
		} else {
			value = policy
		}
	}
	if err := owner.Settings.Set(providerconfig.OnExhausted, value); err != nil {
		return nil, refusal(err)
	}
	askedCfg := asked.Settings.Config()
	after, ok := s.providers.Instance(askedCfg, asked.ID)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "Exhaustion policy saved, but failed to reload "+asked.Label()+".")
	}
	return &providerv1.SetOnExhaustedResponse{Provider: s.message(askedCfg, after, s.transports.Factories(), s.credentials.Look())}, nil
}

// SetModelTimeouts updates per-model request and stream idle timeouts, preserving sibling models and dotted model IDs.
func (s *service) SetModelTimeouts(ctx context.Context, request *providerv1.SetModelTimeoutsRequest) (*providerv1.SetModelTimeoutsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	model := strings.TrimSpace(request.GetModel())
	if model == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Specify a model name.")
	}
	timeout := request.GetTimeout()
	reqSeconds := timeout.GetTimeoutSeconds()
	staleSeconds := timeout.GetStaleTimeoutSeconds()
	if math.IsNaN(reqSeconds) || math.IsInf(reqSeconds, 0) || reqSeconds < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Request timeout must be a non-negative number of seconds.")
	}
	if math.IsNaN(staleSeconds) || math.IsInf(staleSeconds, 0) || staleSeconds < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Idle timeout must be a non-negative number of seconds.")
	}
	entry := map[string]any{}
	for _, timeout := range []struct {
		key     string
		seconds float64
	}{{providerconfig.ModelRequestTimeout, reqSeconds}, {providerconfig.ModelStaleTimeout, staleSeconds}} {
		if timeout.seconds <= 0 {
			continue
		}
		value, err := timeoutChecked(cfg, instance, timeout.key, timeout.seconds)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		entry[timeout.key] = value
	}
	if len(entry) > 0 && !timed(cfg, instance, model) {
		listed, err := s.listedModel(ctx, cfg, instance, model)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		model = listed
	}
	if err := keepModelTimeout(cfg, instance, model, entry); err != nil {
		return nil, refusal(err)
	}
	after, ok := s.providers.Instance(cfg, instance.ID)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "Model timeouts saved, but failed to reload "+instance.Label()+".")
	}
	return &providerv1.SetModelTimeoutsResponse{Provider: s.message(cfg, after, s.transports.Factories(), s.credentials.Look())}, nil
}

// RemoveModelTimeouts deletes per-model timeout overrides for a model and returns the updated provider.
func (s *service) RemoveModelTimeouts(ctx context.Context, request *providerv1.RemoveModelTimeoutsRequest) (*providerv1.RemoveModelTimeoutsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	model := strings.TrimSpace(request.GetModel())
	if model == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Specify a model name.")
	}
	if err := keepModelTimeout(cfg, instance, model, nil); err != nil {
		return nil, refusal(err)
	}
	after, ok := s.providers.Instance(cfg, instance.ID)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "Model timeouts removed, but failed to reload "+instance.Label()+".")
	}
	return &providerv1.RemoveModelTimeoutsResponse{Provider: s.message(cfg, after, s.transports.Factories(), s.credentials.Look())}, nil
}

// modelTimeoutsOf converts a provider's configured per-model timeout overrides into proto entries.
func modelTimeoutsOf(instance provider.Instance) map[string]*providerv1.ModelTimeout {
	table, _ := instance.Settings.Get(providerconfig.ModelTimeouts).(map[string]any)
	if len(table) == 0 {
		return nil
	}
	var out map[string]*providerv1.ModelTimeout
	for model, raw := range table {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		reqSeconds := cast.ToFloat64(entry[providerconfig.ModelRequestTimeout])
		staleSeconds := cast.ToFloat64(entry[providerconfig.ModelStaleTimeout])
		if reqSeconds <= 0 && staleSeconds <= 0 {
			continue
		}
		if out == nil {
			out = map[string]*providerv1.ModelTimeout{}
		}
		out[model] = &providerv1.ModelTimeout{
			TimeoutSeconds:      max(reqSeconds, 0),
			StaleTimeoutSeconds: max(staleSeconds, 0),
		}
	}
	return out
}

// timeoutValue returns an int for whole second counts an int holds so YAML stays compact, or a float64 for any other value.
func timeoutValue(seconds float64) any {
	if math.Trunc(seconds) == seconds && seconds < float64(math.MaxInt) {
		return int(seconds)
	}
	return seconds
}

// timeoutChecked checks seconds against the model_timeouts field key names, as the config checks the value when it reads it back,
// and returns the value to save. A value the field refuses would be saved and then ignored on every read, so it is refused here.
func timeoutChecked(cfg *config.Config, instance provider.Instance, key string, seconds float64) (any, error) {
	value := timeoutValue(seconds)
	_, table, ok := cfg.Setting(instance.Settings.Key(providerconfig.ModelTimeouts))
	if !ok || table.Entry == nil {
		return value, nil
	}
	for _, field := range table.Entry.Fields {
		if field.Key != key {
			continue
		}
		checked, err := field.Check(value)
		if err != nil {
			return nil, fmt.Errorf("%s must be a number of seconds, %s.", field.Title, field.Takes())
		}
		return checked, nil
	}
	return value, nil
}

// keepModelTimeout updates or removes one model entry under model_timeouts without splitting dotted model IDs.
func keepModelTimeout(cfg *config.Config, instance provider.Instance, model string, entry map[string]any) error {
	key := instance.Settings.Key(providerconfig.ModelTimeouts)
	if len(entry) > 0 {
		return cfg.SetNamed(key, entry, model)
	}
	if err := cfg.SetNamed(key, nil, model); err != nil {
		return err
	}
	if left, _ := cfg.Stored(key).(map[string]any); len(left) == 0 {
		return instance.Settings.Set(providerconfig.ModelTimeouts, nil)
	}
	return nil
}
