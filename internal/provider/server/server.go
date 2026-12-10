package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/transport"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Where a credential comes from as a listing says it. A key command is kept in its account, so what it prints counts as kept by icebath
var origins = map[credentials.Origin]providerv1.Origin{
	credentials.Saved:       providerv1.Origin_ORIGIN_SAVED,
	credentials.Environment: providerv1.Origin_ORIGIN_ENVIRONMENT,
	credentials.External:    providerv1.Origin_ORIGIN_EXTERNAL,
	credentials.Unneeded:    providerv1.Origin_ORIGIN_UNNEEDED,
	credentials.Command:     providerv1.Origin_ORIGIN_SAVED,
}

type service struct {
	// The model lists kept for single kinds of provider are gone, so their calls answer as not implemented until the protocol drops them
	providerv1connect.UnimplementedProviderServiceHandler
	config      *config.Config
	providers   *provider.Provider
	transports  *transport.Transport
	credentials *credentials.Credentials
	models      *models.Models
	// What was last found on this computer for a kind of provider of a profile, and when, so the list of kinds does not look again for
	// what it just learned. And the looks under way, each ending as its channel closes, so a kind is looked for once at a time
	mu      sync.Mutex
	found   map[string]finding
	looking map[string]chan struct{}
}

// What looking for a kind's credential on this computer found, and when it was done
type finding struct {
	credential credentials.Credential
	at         time.Time
}

// Mounts the service of the providers on the server and hands it back, for what else in this process tells of the providers the way the
// app does, such as the HTTP API
func Register(host *server.Server, cfg *config.Config, p *provider.Provider, t *transport.Transport, c *credentials.Credentials,
	m *models.Models) providerv1connect.ProviderServiceHandler {
	s := &service{config: cfg, providers: p, transports: t, credentials: c, models: m}
	s.guard()
	// What icebath learned of accounts follows them as they are renamed or removed
	p.Follow(c)
	host.Register(s)
	return s
}

func (s *service) Mount(services *connect.Server) {
	providerv1connect.RegisterProviderServiceHandler(services, s)
}

// Ends the renewals the credentials make behind a page that glanced at a provider, as the server stops
func (s *service) Close() error {
	return s.credentials.Close()
}

// Every provider of the profile as its page shows it, those turned off among them, its settings read in one reading of the profile and the
// credential of each account found once for the listing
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
	// What new sessions start on: the settings that pick it, the provider's default model when the setting names none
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

// Whether a credential gives something a request signs in with: a key, a key minted for each request, or a signature
func holds(credential credentials.Credential) bool {
	return credential.APIKey != "" || credential.Sign != nil || credential.Token != nil
}

// Refusal of a provider the user turned off
func off(instance provider.Instance) *provider.Disabled {
	return &provider.Disabled{ID: instance.ID, Label: instance.Label()}
}

// Provider as a listing shows it: whether it is ready by the one test every screen and the agent use and why not, the account and the
// credential that requests go out with now, the credential found outside its accounts, and each account, those the default profile lends
// it after its own. Each credential read once in the look given. Every setting it shows is as the user wrote it, every ${NAME} kept, so a
// page that saves one back keeps its references
func (s *service) message(cfg *config.Config, instance provider.Instance, wired map[provider.APIMode]provider.Factory,
	look *credentials.Look) *providerv1.Provider {
	spec := instance.Spec
	_, usable := wired[spec.Mode]
	viewed, unready := look.View(instance, "", "", wired)
	using, credential := viewed.Account, sourced(viewed.Account, viewed.Credential)
	standard := s.models.DefaultModel(cfg, instance)
	message := &providerv1.Provider{
		Name:         instance.ID,
		Spec:         spec.Name,
		DisplayName:  instance.Label(),
		Description:  spec.Description,
		SignupUrl:    spec.SignupURL,
		BaseUrl:      shownAddress(instance, credential),
		ApiMode:      string(spec.Mode),
		DefaultModel: instance.Model.Put(standard),
		Models:       instance.Listed,
		Aliases:      spec.Aliases,
		Local:        spec.Local,
		Aggregator:   spec.Aggregator,
		KeyEnv:       spec.KeyEnvNames(),
		Keyed:        spec.Keyed(),
		Section:      instance.Settings.Prefix(),
		Usable:       instance.Known && usable && cmp.Or(credential.BaseURL, spec.BaseURL) != "",
		Account:      instance.Account,
		Known:        instance.Known,
		Hidden:       !instance.Offered(),
		Usage:        spec.AccountUsage != nil,
		OnExhausted:  instance.Settings.WrittenString(providerconfig.OnExhausted),
		Pinned:       instance.Pinned,
		Rotate:       instance.Rotate,
		Ignored:      cast.ToStringSlice(instance.Settings.Written(providerconfig.Ignored)),
		Ready:        unready == nil,
		Own:          instance.Own,
		SignsIn:      spec.SignIn,
		Disabled:     instance.Disabled,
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
		message.CredentialOrigin, message.CredentialSource, message.Using = origins[credential.Origin], credential.Source, using.Name
	}
	if outside, ok := look.Credential(credentials.Outside(instance)); ok && holds(outside) {
		message.OutsideOrigin, message.OutsideSource = origins[outside.Origin], outside.Source
		message.OutsideUsed = unready == nil && using.Name == "" && holds(credential)
	}
	for _, name := range instance.Accounts {
		message.Accounts = append(message.Accounts, s.account(instance, name, message.GetUsing(), look))
	}
	// The accounts a provider of a named profile with none of its own borrows are listed as those of the profile that keeps them, with
	// the lender's choice among them, which is the one its requests take and its account verbs change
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
	return message
}

// Address requests to the provider go to as a user reads it: the one its credential names, otherwise its own, each as the settings it was
// read from write it
func shownAddress(instance provider.Instance, credential credentials.Credential) string {
	if credential.BaseURL != "" {
		return instance.Address.Put(credential.Address.Put(credential.BaseURL))
	}
	return instance.Address.Put(instance.Spec.BaseURL)
}

// Account that requests to the provider go out with now, empty for the credential outside its accounts and while it is not ready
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
			DetectedOrigin: origins[detected.Origin],
			DetectedSource: detected.Source,
			KeyEnv:         spec.KeyEnvNames(),
			Aliases:        spec.Aliases,
			Keyed:          spec.Keyed(),
			Rank:           uint32(max(spec.Rank, 0)),
			SignsIn:        spec.SignIn,
			Own:            spec.Own(),
			NeedsAddress:   spec.BaseURL == "",
		}
		for _, instance := range instances {
			if instance.Spec.Name == spec.Name {
				message.Providers = append(message.Providers, instance.ID)
			}
		}
		response.Specs = append(response.Specs, message)
	}
	return response, nil
}

// Longest the list of kinds waits to learn what is already on this computer for them, and how long what it learned stays good
const (
	detectWait = 1500 * time.Millisecond
	detectKeep = time.Minute
)

// What is found on this computer for each of the kinds, all looked for at once: looking for a cloud sign-in asks services that can take
// seconds to say no, and the list of kinds does not wait for them. A kind still being looked for when the wait is over counts as not
// found now, and what the look finds is kept for the next list. A kind a look is under way for already, started by a list before, is not
// looked for again: this list waits for that look instead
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
		return instance, connect.NewError(connect.CodeNotFound, "The profile "+cfg.Profile()+" has no provider named "+name+".")
	}
	return instance, nil
}

// Provider of the profile by name, and the provider whose accounts its account verbs act on with the settings of the profile that keeps
// them: the provider itself, or for one of a named profile that borrows the default profile's accounts, having none of its own, the
// default profile's provider that lends them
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

// Profile that keeps the owner's accounts when it is another than the one the provider was asked of, which lends them; empty for the
// provider's own
func lentFrom(asked, owner provider.Instance) string {
	if from := owner.Settings.Profile(); from != "" && from != asked.Settings.Profile() {
		return from
	}
	return ""
}

// Words that follow the title of an account another profile lends: of the profile it is kept in. Empty for an account of the provider's
// own
func lentOf(asked, owner provider.Instance) string {
	if from := lentFrom(asked, owner); from != "" {
		return " of the profile " + from
	}
	return ""
}

// Account of the provider that keeps it as a listing shows it, naming the profile that keeps it when that profile lends it to the provider
// asked of
func (s *service) shown(asked, owner provider.Instance, name string, look *credentials.Look) *providerv1.Account {
	message := s.account(owner, name, s.inUse(asked, look), look)
	message.FromProfile = lentFrom(asked, owner)
	return message
}

// Models the provider offers with what is known of each: their windows, prices and what they can do. With why it gave no list of its own
// when it gave none. Refused while the provider is not ready, saying why. A provider turned off is never asked: nothing is answered for it
// but why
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
	// Reading the list asks the provider, so it goes out as a request does, its sign-in renewed when due
	route, err := s.credentials.Route(ctx, instance, "", nil)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	// A picker over many providers asks for what is kept, which answers at once, and the listings without a fresh row are read behind it
	var catalog models.Catalog
	kept := true
	if request.GetCached() {
		catalog, kept = s.models.CachedCatalog(cfg, route)
		s.models.Warm(ctx, cfg, []provider.Route{route})
	} else {
		catalog = s.models.Catalog(ctx, cfg, route, request.GetRefresh())
	}
	// What is known of each model is read in one reading of the profile
	cfg = cfg.Reading()
	response := &providerv1.ModelsResponse{Models: catalog.IDs, Fallback: catalog.StandIn || !kept}
	switch {
	case catalog.Unlisted != nil:
		response.Unlisted = catalog.Unlisted.Reason(instance.Label())
	case len(catalog.IDs) == 0 && kept:
		response.Unlisted = instance.Label() + " has no readable model list."
	}
	for _, row := range catalog.Rows {
		response.Details = append(response.Details, s.detail(cfg, route, row))
	}
	// What holds back the provider's accounts, for a picker to say: every account benched until a time, or each model no usable account
	// can take until a time
	limits := s.credentials.Limits(instance, catalog.IDs)
	if !limits.Account.IsZero() {
		response.AccountLimitedUntil = timestamppb.New(limits.Account)
	}
	for _, detail := range response.Details {
		if until, ok := limits.Models[detail.GetId()]; ok {
			detail.LimitedUntil = timestamppb.New(until)
		}
	}
	return response, nil
}

// detail returns what is known of one model of the provider's list: its window and output cap, its reasoning, what it can do and its
// price, each read from the facts the catalog holds for it.
func (s *service) detail(cfg *config.Config, route provider.Route, row models.CatalogRow) *providerv1.Model {
	facts := row.Facts
	detail := &providerv1.Model{Id: facts.ID, Note: row.Note, Context: int64(facts.Window), MaxOutput: int64(facts.MaxOutput),
		Abilities: models.Abilities(facts)}
	if reasoning := facts.Reasoning; reasoning.Known {
		detail.Reasoning = new(reasoning.Takes)
		detail.Efforts = facts.EffortsFor(provider.ReasoningFieldsOf(route.Mode).Effort)
		detail.MandatoryReasoning = !facts.TurnsOff(provider.ReasoningFieldsOf(route.Mode))
	}
	model := route
	model.Model = facts.ID
	if price, ok := s.models.ShownPrice(cfg, model); ok {
		detail.InputPrice, detail.OutputPrice, detail.CacheReadPrice = price.Input, price.Output, price.CacheRead
	}
	return detail
}

// What the provider says the account in use may still spend, the reading remembered for its route, with what the provider answered as
// JSON. A read that failed answers with the reading kept for the route while that one is fresh and says something of the account. A
// provider turned off is never asked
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
			return nil, connect.NewError(connect.CodeNotFound, "No connected provider in the profile "+cfg.Profile()+" reports remaining usage.")
		}
	}
	instance, err := s.instance(ctx, request.GetProfile(), name)
	if err != nil {
		return nil, err
	}
	if instance.Spec.AccountUsage == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, instance.Label()+" can't say how much its accounts may still use.")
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

func (s *service) Add(ctx context.Context, request *providerv1.AddRequest) (*providerv1.AddResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	instance, err := s.providers.Add(cfg, request.GetSpec(), request.GetName(), request.GetTitle(), request.GetBaseUrl())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return &providerv1.AddResponse{Provider: s.message(cfg, instance, s.transports.Factories(), s.credentials.Look())}, nil
}

func (s *service) Remove(ctx context.Context, request *providerv1.RemoveRequest) (*providerv1.RemoveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	removed, err := s.remove(ctx, cfg, instance.ID)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &providerv1.RemoveResponse{Cleared: removed.Variables, Named: removed.Named, Said: said("Removed "+instance.Label()+".", removed)}, nil
}

// Removes the provider, then the model lists kept for it once it is gone, so a provider added later under its name asks its own server
func (s *service) remove(ctx context.Context, cfg *config.Config, id string) (provider.Removed, error) {
	removed, err := s.providers.Remove(ctx, cfg, id)
	if _, kept := s.providers.Instance(cfg, id); !kept {
		if forgot := s.models.Forget(cfg, id); forgot != nil {
			log.Warn().Str("provider", id).Err(forgot).Msg("The model lists kept for a removed provider could not be cleared")
		}
	}
	return removed, err
}

// said returns what a removal did in a sentence or two: the action, then every variable it cleared from the keys file, the sentences given
// after it, and what referred to the removed item.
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

func (s *service) Rename(ctx context.Context, request *providerv1.RenameRequest) (*providerv1.RenameResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	to, err := s.providers.Rename(ctx, cfg, instance.ID, request.GetTitle())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	renamed, err := s.instance(ctx, request.GetProfile(), to)
	if err != nil {
		return nil, err
	}
	return &providerv1.RenameResponse{Provider: s.message(cfg, renamed, s.transports.Factories(), s.credentials.Look())}, nil
}

// Gives the provider the address of its server. The credentials kept for another origin are never carried to the new one: a move with no
// key given writes nothing and answers with the two addresses, so the key for the new one is asked first; a key given, the empty one
// among them, drops them and keeps it in the account in use, saying what went
func (s *service) SetAddress(ctx context.Context, request *providerv1.SetAddressRequest) (*providerv1.SetAddressResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	done, err := s.providers.SetAddress(ctx, cfg, instance.ID, request.GetAddress(), request.Key)
	if moved, ok := errors.AsType[*provider.Moved](err); ok {
		return &providerv1.SetAddressResponse{Provider: s.message(cfg, instance, s.transports.Factories(), s.credentials.Look()), Said: moved.Error(),
			NeedsKey: true, From: moved.From, To: moved.To}, nil
	}
	if err != nil {
		if _, locked := errors.AsType[*config.LockedError](err); locked {
			return nil, refusal(err)
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	after, ok := s.providers.Instance(cfg, instance.ID)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "The address was saved, but icebath can't read "+instance.Label()+" back.")
	}
	return &providerv1.SetAddressResponse{Provider: s.message(cfg, after, s.transports.Factories(), s.credentials.Look()),
		Said: readdressed(cfg, instance, after, request.Key, done)}, nil
}

// What an address change did, in sentences a user reads: where the provider's requests go now, the credentials it dropped that were kept
// for the old address with the variables it cleared and the accounts it removed for keeping nothing else, and where the key given went
func readdressed(cfg *config.Config, before, after provider.Instance, key *string, done provider.Readdressed) string {
	label := after.Label()
	address := after.Address.Put(after.Spec.BaseURL)
	said := []string{label + " sends its requests to " + address + "."}
	if _, setting, ok := cfg.Setting(after.Settings.Key(providerconfig.BaseURL)); ok {
		if source, variable := cfg.Source(setting); source == config.FromEnvironment {
			said = []string{"The address is saved, but " + variable + " sets the one " + label + " uses, so its requests still go to " + address + "."}
		}
	}
	if len(done.Dropped) > 0 {
		said = append(said, "Removed what was kept for "+before.Address.Put(before.Spec.BaseURL)+": "+strs.And(done.Dropped)+".")
	}
	if len(done.Variables) > 0 {
		said = append(said, "Cleared "+strs.And(done.Variables)+" from your keys file.")
	}
	if len(done.Accounts) > 0 {
		titles := make([]string, len(done.Accounts))
		for i, name := range done.Accounts {
			titles[i] = before.AccountTitle(name)
		}
		line := "Removed the account " + titles[0] + ", which kept nothing else."
		if len(titles) > 1 {
			line = "Removed the accounts " + strs.And(titles) + ", which kept nothing else."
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
			said = append(said, "The new key is kept in the account "+after.AccountTitle(taker)+".")
		}
	case len(done.Dropped) > 0:
		said = append(said, label+" keeps no key for "+address+". Connect one in /providers when the server asks for one.")
	}
	return strings.Join(said, " ")
}

// Turns the provider on or off. One turned off keeps its settings and accounts, and nothing sends it requests or asks it for models until
// it is turned on again; a setting that picks it for new sessions is said to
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
		return &providerv1.SetEnabledResponse{Said: label + " is on already."}, nil
	case instance.Disabled != on:
		said = []string{label + " is off already."}
	default:
		if err := s.providers.SetEnabled(cfg, instance.ID, on); err != nil {
			return nil, refusal(err)
		}
		if on {
			return &providerv1.SetEnabledResponse{Said: label + " is on, so requests and model lists use it again."}, nil
		}
		said = []string{label + " is off. It keeps its settings and accounts, and nothing sends it requests or asks it for models until you " +
			"turn it on again."}
	}
	if note := s.offNote(cfg, instance); note != "" {
		said = append(said, note)
	}
	return &providerv1.SetEnabledResponse{Said: strings.Join(said, " ")}, nil
}

// What turning the provider off leaves to do: the settings that still pick it for new sessions or for a feature's own requests, which
// take no requests from it while it is off. Empty when none names it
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
		return naming[0] + " still names " + instance.Label() + ". Pick another provider there, or with /model for new sessions."
	}
	return strs.And(naming) + " still name " + instance.Label() + ". Pick another provider there, or with /model for new sessions."
}

// Saves a model of the provider as the model new sessions of the profile start on: checked as /model checks a model, refused when the
// settings never allow it or when the guards warn of it and the pick carries no confirmation of them, and written with the provider to
// the two settings that keep the choice, in one write of the settings file. A confirmed pick counts as accepted for good, as the
// profile's model runs where nobody is asked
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
		return nil, connect.NewError(connect.CodeUnimplemented, "No plugin keeps the model new sessions start on, so the pick can't be saved.")
	}
	if instance.Disabled {
		return nil, connect.NewError(connect.CodeFailedPrecondition, off(instance).Error())
	}
	model := strings.TrimSpace(request.GetModel())
	if err := s.checkModel(ctx, cfg, instance, model); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	// The pick is judged on the route the guards judged it on when they were asked, so a confirmation made then carries over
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
		noted = " icebath won't ask about " + model + " again because it is the profile's model."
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
	return &providerv1.SetPrimaryResponse{Said: "New sessions start on " + model + " of " + instance.Label() + "." + noted}, nil
}

// Signs the profile out of a provider: its account in use, or every account and every credential it finds outside them, and the settings
// that pick it for new sessions. A provider of a named profile left with no account of its own uses the default profile's accounts, which
// is said, as only a sign-out there removes them
func (s *service) SignOut(ctx context.Context, request *providerv1.SignOutRequest) (*providerv1.SignOutResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	target, found := s.signingOut(cfg, request.GetProvider())
	_, borrowed := s.credentials.Lender(target)
	out, err := s.providers.SignOut(ctx, cfg, request.GetProvider(), request.GetAll(), s.outside)
	if err != nil {
		return nil, refusal(err)
	}
	if after, ok := s.providers.Instance(cfg, target.ID); found && ok {
		if lender, lends := s.credentials.Lender(after); lends {
			from := lender.Settings.Profile()
			if borrowed {
				out.Said += " " + after.Label() + " still uses the accounts of the profile " + from + ". Sign out there to remove them."
			} else {
				out.Said += " " + after.Label() + " now uses the accounts of the profile " + from + ", as this profile keeps none. Sign out there to " +
					"remove them."
			}
		}
	}
	return &providerv1.SignOutResponse{Said: out.Said, Cleared: out.Cleared, Reset_: out.Reset}, nil
}

// Provider of the profile a sign-out names, as the sign-out finds it, those turned off among them: the one with the name as its id,
// otherwise the first of the kind the name or an alias of a kind names. With no name, the one the first setting keeping a choice of
// provider names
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

// Source of the credential from outside its accounts the provider still finds, by the variable or the program it names, the way a provider
// leaves one out: without the secret store that supplied the variable. Empty for none
func (s *service) outside(instance provider.Instance) string {
	found, ok := s.credentials.Credential(credentials.Outside(instance))
	if !ok || !holds(found) {
		return ""
	}
	return credentials.SourceName(found.Source)
}

// Keeps a credential in an account of the provider, the account named, the one that signs in as the same identity, or a new one. An
// account of the default profile the provider borrows is connected again where that profile keeps it. The account takes the credential in
// place of the one it kept and of every limit and refusal that one ran into. A key is tried against the provider's list of models and a
// sign-in of another program is looked for where the server runs; one refused puts the provider and the profile's keys file back as they
// were. A provider turned off is never asked
func (s *service) Connect(ctx context.Context, request *providerv1.ConnectRequest) (*providerv1.ConnectResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	asked, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	fields := map[string]any{}
	for name, text := range request.GetFields() {
		var value any
		if err := yaml.Unmarshal([]byte(text), &value); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("The value given for %s can't be read: %s.", name,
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
		return nil, connect.NewError(connect.CodeInternal, "The account was kept, but icebath can't read it back.")
	}
	instance = kept
	if lentFrom(asked, instance) == "" {
		asked = instance
	}
	// The new credential of an account is not held to what its old one ran into: the account starts again with no limit and no refusal
	if existed {
		if _, err := s.credentials.Reset(credentials.Of(instance, name)); err != nil {
			log.Warn().Str("provider", instance.ID).Str("account", name).Err(err).Msg("The limits of a connected account could not be cleared")
		}
	}
	// A connection that is not kept leaves the provider and the profile's keys file as they were before it
	refuse := func(code connect.Code, why string) (*providerv1.ConnectResponse, error) {
		if err := settings.Replace(before); err != nil {
			return nil, err
		}
		if err := restoreKeys(cfg, keys); err != nil {
			return nil, err
		}
		return nil, connect.NewError(code, why)
	}
	// The sign-in of another program is read where the server runs, with the account's own environment, which may not be where the user
	// asked for it: an account that would use one the server does not find is not kept
	look := s.credentials.Look()
	if program, _ := fields[providerconfig.Program].(string); strings.TrimSpace(program) != "" {
		if missing := look.Missing(credentials.Of(instance, name)); missing != "" {
			return refuse(connect.CodeFailedPrecondition, missing)
		}
	}
	// A key is kept only once the provider takes it: its list of models is asked for with the new account
	keyed := fields[providerconfig.APIKeyField] != nil || fields[providerconfig.KeyEnv] != nil || fields[providerconfig.KeyCmd] != nil
	switch {
	case instance.Disabled:
	case keyed:
		if refused := s.keyRefused(ctx, cfg, instance, name); refused != "" {
			return refuse(connect.CodePermissionDenied, refused)
		}
	default:
		if route, err := s.through(ctx, instance, name); err == nil {
			s.models.Catalog(ctx, cfg, route, true)
		}
	}
	return &providerv1.ConnectResponse{Account: s.shown(asked, instance, name, look)}, nil
}

// restoreKeys puts the profile's keys file back as it was before a connection that is not kept: each variable the connection saved or
// changed takes its old value again, one it added goes, and one it cleared comes back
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

// keyRefused asks the provider for its list of models with the account's key, and says why when it refused the key, could not be reached,
// or the account can't take a request. A provider with no list to ask for, or one that answered in any other way, takes the key.
func (s *service) keyRefused(ctx context.Context, cfg *config.Config, instance provider.Instance, account string) string {
	route, err := s.through(ctx, instance, account)
	if err != nil {
		return strs.Full(err.Error())
	}
	if catalog := s.models.Catalog(ctx, cfg, route, true); catalog.Unlisted != nil && catalog.Unlisted.Refused() {
		return catalog.Unlisted.Reason(instance.Label())
	}
	return ""
}

// Route of a request to the provider with the account alone, whichever account the provider's choice would take, for a check of the
// credential just kept in it. An error saying why when that account can't take a request now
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
		return route, fmt.Errorf("%s can't send requests with the account %s now.", instance.Label(), instance.AccountTitle(account))
	}
	return route, nil
}

// Account of the provider that signs in as the identity, which a sign-in as the same one connects again rather than adding a second;
// empty for none or no identity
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

func (s *service) RemoveAccount(ctx context.Context, request *providerv1.RemoveAccountRequest) (*providerv1.RemoveAccountResponse, error) {
	asked, owner, cfg, err := s.holder(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	title := owner.AccountTitle(request.GetAccount())
	removed, err := s.providers.RemoveAccount(ctx, cfg, owner.ID, request.GetAccount())
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	var after []string
	if from := lentFrom(asked, owner); from != "" {
		after = []string{"It was an account of the profile " + from + ", which this profile uses."}
	}
	return &providerv1.RemoveAccountResponse{Cleared: removed.Variables, Named: removed.Named,
		Said: said("Removed the account "+title+".", removed, after...)}, nil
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
		return &providerv1.SetTurnsResponse{Said: title + " now takes turns."}, nil
	case request.GetOn():
		return &providerv1.SetTurnsResponse{Said: title + " takes turns once " + owner.Label() + " uses Take turns."}, nil
	}
	return &providerv1.SetTurnsResponse{Said: title + " no longer takes turns."}, nil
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
	// A source is turned by the variable or program it names, whichever store supplied the variable
	source := credentials.SourceName(request.GetSource())
	if _, err := s.providers.SetOutside(cfg, instance.ID, source, request.GetOn()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	what := credentials.Words(credentials.Credential{Origin: credentials.External, Source: source})
	if config.EnvName(source) {
		what = credentials.Words(credentials.Credential{Origin: credentials.Environment, Source: source})
	}
	if request.GetOn() {
		return &providerv1.SetOutsideResponse{Said: instance.Label() + " uses " + what + " again."}, nil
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
		return &providerv1.SetOfferedResponse{Said: instance.Label() + " is listed in the model list."}, nil
	}
	return &providerv1.SetOfferedResponse{Said: instance.Label() + " is no longer listed in the model list."}, nil
}
