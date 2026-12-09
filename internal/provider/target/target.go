// Package target is where a piece of work runs: a provider of the profile by its id and a model of it, with how hard and how fast the
// model works and the models it falls back to. And the one resolver that turns a target into the provider and the route a request takes.
// The main model of a session, a mixture, a model shortcut, a helper model and a subagent are each a target
package target

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Where a piece of work runs. An empty field takes what the place the target is read for gives
type Target struct {
	// Provider of the profile, by its id
	Provider string
	Model    string
	// Reasoning effort and speed, by the words the settings keep them in
	Effort string
	Speed  string
	// Models tried in turn when the model fails, each "<provider id>:<model>"
	Fallbacks []string
	// Server address the target runs on in place of its provider's, its API key and the variable holding the key, each as written with
	// every ${NAME} kept, as a model shortcut gives them
	BaseURL, APIKey, KeyEnv string
}

// The target with each field it leaves empty taken from the other. The address and key go with the provider they are taken with
func (t Target) Over(other Target) Target {
	if t.Provider == "" {
		t.Provider = other.Provider
		if t.Model == "" {
			t.Model = other.Model
		}
		if t.BaseURL == "" && t.APIKey == "" && t.KeyEnv == "" {
			t.BaseURL, t.APIKey, t.KeyEnv = other.BaseURL, other.APIKey, other.KeyEnv
		}
	}
	if t.Effort == "" {
		t.Effort = other.Effort
	}
	if t.Speed == "" {
		t.Speed = other.Speed
	}
	if t.Fallbacks == nil {
		t.Fallbacks = other.Fallbacks
	}
	return t
}

// What resolves targets on the providers of a profile
type Resolver struct {
	Providers   *provider.Registry
	Credentials *credentials.Registry
	Models      *models.Models
}

// How the account of a route is read: for a request about to go out under its context, or for a view that changes nothing. The zero
// Read reads for a view on the account the provider's choice gives
type Read struct {
	credentials *credentials.Registry
	ctx         context.Context
	// A request renews what is due and may ask the provider, a view reads everything as it is kept
	request bool
	// Seat whose account the reading keeps to on each provider, otherwise the account of the name held while the provider's choice
	// allows it
	seat *credentials.Seat
	held string
}

// Reading for a request of no session under the context given: its account renewed when due, chosen as the provider's choice gives
func (r Resolver) Request(ctx context.Context) Read {
	return Read{credentials: r.Credentials, ctx: ctx, request: true}
}

// Reading for a request of a session under the context given: the session kept on the account its seat holds
func (r Resolver) Seated(ctx context.Context, seat *credentials.Seat) Read {
	return Read{credentials: r.Credentials, ctx: ctx, request: true, seat: seat}
}

// Reading for a view, everything read as it is kept, on the account of the name given while the provider's choice allows it
func (r Resolver) View(held string) Read {
	return Read{credentials: r.Credentials, ctx: context.Background(), held: held}
}

// Reading for a view of a session, everything read as it is kept, on the account its seat holds on each provider
func (r Resolver) Viewed(seat *credentials.Seat) Read {
	return Read{credentials: r.Credentials, ctx: context.Background(), seat: seat}
}

// The reading with what it leaves out taken from the resolver: its credentials, and a context that never ends for a view
func (g Read) filled(r Resolver) Read {
	if g.credentials == nil {
		g.credentials = r.Credentials
	}
	if g.ctx == nil {
		g.ctx = context.Background()
	}
	return g
}

// Route of the model on the provider with the account the reading takes
func (g Read) Route(instance provider.Instance, model string) (provider.Route, error) {
	if g.request {
		return g.credentials.Route(g.ctx, instance, model, g.seat)
	}
	held := g.held
	if g.seat != nil {
		held = g.seat.AccountOn(instance.ID)
	}
	viewed, err := g.credentials.View(instance, model, held, nil)
	return viewed.Route, err
}

// Route of the model on the provider as the reading reads it, on no session's account, so no seat is taken or moved
func (g Read) loose(instance provider.Instance, model string) (provider.Route, error) {
	g.seat, g.held = nil, ""
	return g.Route(instance, model)
}

// Route of the model on the provider sent to the address as written, with the key given, or for no key with the provider's own credential
// only where the address shares the origin it is kept for
func (g Read) direct(instance provider.Instance, model, address, key string) (provider.Route, error) {
	return g.credentials.Direct(g.ctx, instance, model, address, key, g.request)
}

// Key the route goes out with: for a request the one its credential mints now, for a view the one it keeps. Empty when it has none
func (g Read) key(route provider.Route) string {
	if !g.request {
		return strings.TrimSpace(route.APIKey)
	}
	key, err := route.Key(g.ctx)
	if err != nil {
		return ""
	}
	return key
}

// Instance and route of the target on the profile of cfg, the account read as read gives: a model naming one of the profile's shortcuts
// runs where the shortcut says. The provider by its id. The model given, otherwise the provider's default model. An error a user reads when
// the target names no provider, the profile has no provider of the id, or the provider can't take the request
func (r Resolver) Resolve(cfg *config.Config, t Target, read Read) (provider.Instance, provider.Route, error) {
	return r.At(cfg, r.Expand(cfg, t), read)
}

// The target with a model naming one of the profile's shortcuts replaced by the shortcut's model, its provider by the shortcut's when the
// shortcut names one, and its address and key by the shortcut's
func (r Resolver) Expand(cfg *config.Config, t Target) Target {
	if shortcut, ok := r.Shortcut(cfg, t.Model); ok {
		t.Model = shortcut.Model
		if shortcut.Provider != "" {
			t.Provider = shortcut.Provider
		}
		t.BaseURL, t.APIKey, t.KeyEnv = shortcut.BaseURL, shortcut.APIKey, shortcut.KeyEnv
	}
	return t
}

// Instance and route of the target as it names them, its model taken as a model of the provider even where it is a shortcut's name. A
// target with an address of its own runs on its provider moved to that address, on the first provider of the profile whose address is the
// user's to give when it names none. It goes there with its own key, otherwise with the provider's credential when the provider's own
// address shares the origin, otherwise with a key another provider of the profile keeps for that origin or whose kind owns the host,
// otherwise with none. A target with its own key and no address runs at its provider's address with that key. A provider turned off is
// refused with *provider.Disabled
func (r Resolver) At(cfg *config.Config, t Target, read Read) (provider.Instance, provider.Route, error) {
	read = read.filled(r)
	written := strings.TrimSpace(t.BaseURL)
	address := strings.TrimRight(strings.TrimSpace(cast.ToString(cfg.Expanded(written))), "/")
	id := strings.TrimSpace(t.Provider)
	if id == "" && address != "" {
		if server, ok := r.server(cfg); ok {
			id = server.ID
		}
	}
	if id == "" {
		return provider.Instance{}, provider.Route{}, errors.New("No provider is set. Pick a model with /model.")
	}
	instance, ok := r.Providers.Instance(cfg, id)
	if !ok {
		return instance, provider.Route{}, fmt.Errorf("The profile %s has no provider %s. Add it in /providers, or pick another with /model.",
			cfg.Profile(), id)
	}
	if instance.Disabled {
		return instance, provider.Route{}, &provider.Disabled{ID: instance.ID, Label: instance.Label()}
	}
	model := strings.TrimSpace(t.Model)
	if model == "" && r.Models != nil {
		model = r.Models.DefaultModel(cfg, instance)
	}
	key := ownKey(cfg, t)
	if address == "" {
		if key == "" {
			route, err := read.Route(instance, model)
			return instance, route, err
		}
		route, err := read.direct(instance, model, ownAddress(cfg, instance), key)
		return instance, route, err
	}
	if err := checkAddress(written, address); err != nil {
		return instance, provider.Route{}, err
	}
	at := r.moved(instance, written, address)
	if key == "" && reuses(instance.Spec.BaseURL, address) {
		// On the provider's own origin its accounts and the credential outside them go with the request as they do to its own address
		route, err := read.Route(at, model)
		return at, route, err
	}
	if key == "" {
		key = r.lent(cfg, instance, model, written, address, read)
	}
	// The provider goes to Direct at its own address with its kind made for the new one, so a credential of its own is judged by the
	// origin it is kept for
	kept := at
	kept.Spec.BaseURL, kept.Address = instance.Spec.BaseURL, instance.Address
	route, err := read.direct(kept, model, written, key)
	return at, route, err
}

// Address of the provider as its settings write it, every ${NAME} kept, when that is what it reads as, otherwise as it reads
func ownAddress(cfg *config.Config, instance provider.Instance) string {
	read := strings.TrimRight(strings.TrimSpace(instance.Spec.BaseURL), "/")
	written := strings.TrimSpace(instance.Address.As)
	if written != "" && strings.TrimRight(strings.TrimSpace(cast.ToString(cfg.Expanded(written))), "/") == read {
		return written
	}
	return read
}

// Key a target gives for its place: its API key with each ${NAME} read, otherwise the value of the variable its key variable names. Empty
// for none, also for an API key whose reference names a variable set nowhere, which then never falls back to the key variable
func ownKey(cfg *config.Config, t Target) string {
	if written := strings.TrimSpace(t.APIKey); written != "" {
		key := strings.TrimSpace(cast.ToString(cfg.Expanded(written)))
		if config.Referencing(key) {
			return ""
		}
		return key
	}
	if name := strings.TrimSpace(cast.ToString(cfg.Expanded(strings.TrimSpace(t.KeyEnv)))); name != "" && !config.Referencing(name) {
		return strings.TrimSpace(cfg.Getenv(name))
	}
	return ""
}

// Why a target's address can't take a request, nil when it can: an address whose reference names a variable set nowhere, or one that is
// not a web address
func checkAddress(written, address string) error {
	if config.Referencing(address) {
		return fmt.Errorf("The model shortcut's address %s reads a variable that is not set. Set the variable, or change the address "+
			"of the shortcut.", written)
	}
	if origin := httpx.BaseOrigin(address); origin.Host == "" || origin.Scheme != "http" && origin.Scheme != "https" {
		return fmt.Errorf("The model shortcut's address %s is not a web address. Give an address that starts with http:// or "+
			"https://.", written)
	}
	return nil
}

// First provider of the profile whose address is the user's to give, as a server of their own's is: where a target with an address of its
// own and no provider runs
func (r Resolver) server(cfg *config.Config) (provider.Instance, bool) {
	for _, instance := range r.Providers.Instances(cfg) {
		if instance.Own && instance.Known {
			return instance, true
		}
	}
	return provider.Instance{}, false
}

// The provider moved to the address: its kind made again for the address the way its own settings make it, and the address kept as it is
// written beside what it reads as
func (r Resolver) moved(instance provider.Instance, written, address string) provider.Instance {
	spec, known := r.Providers.Spec(instance.Spec.Name)
	if !known {
		spec = instance.Spec
	}
	spec.DisplayName, spec.BaseURL = instance.Spec.DisplayName, address
	if mode := instance.Settings.GetString(providerconfig.APIMode); provider.KnownMode(mode) {
		spec.Mode = provider.APIMode(mode)
	}
	if known && spec.Resolve != nil {
		spec = spec.Resolve(spec, instance.Settings)
	}
	spec.Owned = instance.Own
	instance.Spec = spec
	instance.Address = provider.Written{As: written, Read: address, Set: true}
	return instance
}

// Key another provider of the profile keeps for the address, read as the reading reads routes: first the credential of a provider whose
// own address it may go to, then the credential outside the accounts of a provider, the target's own first, whose kind owns the host of
// the address, read at the address. Empty for none
func (r Resolver) lent(cfg *config.Config, instance provider.Instance, model, written, address string, read Read) string {
	others := r.Providers.Instances(cfg)
	for _, other := range others {
		if other.ID == instance.ID || !reuses(other.Spec.BaseURL, address) {
			continue
		}
		if route, err := read.loose(other, model); err == nil {
			if key := read.key(route); key != "" {
				return key
			}
		}
	}
	for place, other := range slices.Concat([]provider.Instance{instance}, others) {
		if place > 0 && other.ID == instance.ID || !r.owns(other, address) {
			continue
		}
		if route, err := read.loose(outside(r.moved(other, written, address)), model); err == nil {
			if key := read.key(route); key != "" {
				return key
			}
		}
	}
	return ""
}

// Whether the kind of the provider owns the host of the address, so the credential the provider finds outside its accounts, which the kind
// declares, may go there. Never for a kind whose address is the user's to give
func (r Resolver) owns(instance provider.Instance, address string) bool {
	kind, ok := r.Providers.Spec(instance.Spec.Name)
	return ok && !instance.Own && !kind.Own() && kind.Owns(address)
}

// The provider with its accounts left out, so a reading of it takes the credential outside them alone
func outside(instance provider.Instance) provider.Instance {
	instance.Accounts, instance.Account, instance.Pinned, instance.Rotate = nil, "", false, false
	return instance
}

// Whether a credential kept for the base address may go to the address: the base address itself, or another on its origin reached over
// https or on this computer, so no key goes out in the clear to a place it was not given for
func reuses(base, address string) bool {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	switch {
	case base == "":
		return false
	case base == address:
		return true
	case !httpx.SameBaseOrigin(base, address):
		return false
	}
	origin := httpx.BaseOrigin(address)
	return origin.Scheme == "https" || httpx.Loopback(origin.Host) || net.ParseIP(strings.Trim(origin.Host, "[]")).IsUnspecified()
}

// Shortcuts of the profile by name, each a target of a provider and a model with the address and key it runs on when it gives them. The
// provider empty for one that runs on the provider in effect
func (r Resolver) Shortcuts(cfg *config.Config) map[string]Target {
	return ReadShortcuts(cfg, r.Providers.ShortcutsKey())
}

// Shortcuts the settings keep under the key, by lowercased name, each a target of a provider and a model, with its address, API key and
// key variable as they are written. One with no model left out
func ReadShortcuts(cfg *config.Config, key string) map[string]Target {
	if key == "" {
		return nil
	}
	table, _ := cfg.Get(key).(map[string]any)
	writtenTable, _ := cfg.Written(key).(map[string]any)
	written := map[string]map[string]any{}
	for name, value := range writtenTable {
		if entry, ok := value.(map[string]any); ok {
			written[strings.ToLower(strings.TrimSpace(name))] = entry
		}
	}
	out := map[string]Target{}
	for _, name := range slices.Sorted(maps.Keys(table)) {
		entry, ok := table[name].(map[string]any)
		model := strings.TrimSpace(cast.ToString(entry[ShortcutModel]))
		if !ok || model == "" {
			continue
		}
		name = strings.ToLower(strings.TrimSpace(name))
		as, kept := written[name]
		if !kept {
			as = entry
		}
		out[name] = Target{Provider: strings.TrimSpace(cast.ToString(entry[ShortcutProvider])), Model: model,
			BaseURL: field(as, ShortcutBase), APIKey: field(as, ShortcutKey), KeyEnv: field(as, ShortcutKeyEnv)}
	}
	return out
}

// Text of a field of a shortcut, trimmed, empty for one unset
func field(entry map[string]any, key string) string {
	return strings.TrimSpace(cast.ToString(entry[key]))
}

// Fields of a model shortcut, below its name
const (
	ShortcutModel    = "model"
	ShortcutProvider = "provider"
	ShortcutBase     = "base_url"
	ShortcutKey      = "api_key"
	ShortcutKeyEnv   = "key_env"
)

// The target a model naming one of the profile's shortcuts stands for. false for a model that names none
func (r Resolver) Shortcut(cfg *config.Config, model string) (Target, bool) {
	name := strings.ToLower(strings.TrimSpace(model))
	if name == "" {
		return Target{}, false
	}
	found, ok := r.Shortcuts(cfg)[name]
	return found, ok
}

// Provider and model of an item of a list of models, such as a fallback: the part before the first colon is a provider only when the profile
// has a provider of that id, so a model whose name holds a colon, such as model-a:large, stays whole
func (r Resolver) Split(cfg *config.Config, item string) (providerID, model string) {
	item = strings.TrimSpace(item)
	if before, after, ok := strings.Cut(item, ":"); ok {
		if _, known := r.Providers.Instance(cfg, before); known {
			return strings.ToLower(strings.TrimSpace(before)), strings.TrimSpace(after)
		}
	}
	return "", item
}

// Targets of the fallback list, each entry a provider of the profile and a model. An entry that names no provider of the profile or no
// model is left out
func (r Resolver) Fallbacks(cfg *config.Config, entries []string) []Target {
	var out []Target
	for _, entry := range entries {
		id, model := r.Split(cfg, entry)
		if id == "" || model == "" {
			continue
		}
		out = append(out, Target{Provider: id, Model: model})
	}
	return out
}

// Id of the provider the text a user typed names: an id of the profile's, otherwise the first provider of the kind, or of the kind of the
// alias, it names. false for none
func (r Resolver) ProviderID(cfg *config.Config, text string) (string, bool) {
	instance, ok := r.Providers.Named(cfg, strings.TrimSpace(text))
	return instance.ID, ok
}

// An item of a list of models as the settings keep it, "<provider id>:<model>", from what a user typed: the part before the first colon
// names the provider by its id, its kind or an alias of its kind. An error a user reads when it names no provider of the profile or no
// model follows
func (r Resolver) Canonical(cfg *config.Config, item string) (string, error) {
	item = strings.TrimSpace(item)
	before, after, ok := strings.Cut(item, ":")
	if !ok {
		return "", fmt.Errorf("%s has no provider. Write it as <provider id>:<model>.", item)
	}
	id, found := r.ProviderID(cfg, before)
	if !found {
		return "", fmt.Errorf("The profile %s has no provider %s. Write the model as <provider id>:<model>.", cfg.Profile(), strings.TrimSpace(before))
	}
	model := strings.TrimSpace(after)
	if model == "" {
		return "", fmt.Errorf("%s has no model. Write it as <provider id>:<model>.", item)
	}
	return providerconfig.Pair(id, model), nil
}

// A value a user writes to a setting holding a provider, as the settings keep it: the id of the provider the text names, the words
// given as they are, a reference to a variable as it is written
func (r Resolver) ProviderValue(cfg *config.Config, value any, words ...string) any {
	text, ok := value.(string)
	if !ok || config.Referencing(text) {
		return value
	}
	text = strings.TrimSpace(text)
	if text == "" || slices.Contains(words, text) {
		return text
	}
	if id, ok := r.ProviderID(cfg, text); ok {
		return id
	}
	return text
}

// Why a value kept in a setting holding a provider can't be used, nil when it can: a provider of the profile by its id, one of the words
// given, or nothing. A reference to a variable judged by what it names
func (r Resolver) CheckProvider(cfg *config.Config, value any, words ...string) error {
	text, _ := cfg.Expanded(value).(string)
	if text = strings.TrimSpace(text); text == "" || slices.Contains(words, text) {
		return nil
	}
	if _, ok := r.Providers.Instance(cfg, text); ok {
		return nil
	}
	return fmt.Errorf("The profile %s has no provider %s. Add it in /providers.", cfg.Profile(), text)
}

// A list of models a user writes, as the settings keep it: every item "<provider id>:<model>", a reference to a variable as it is
// written. An error a user reads for an item that names no provider of the profile or no model
func (r Resolver) CanonicalList(cfg *config.Config, value any) (any, error) {
	var items []any
	switch list := value.(type) {
	case []string:
		for _, item := range list {
			items = append(items, item)
		}
	case []any:
		items = list
	default:
		return value, nil
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok || config.Referencing(text) {
			out = append(out, item)
			continue
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		kept, err := r.Canonical(cfg, text)
		if err != nil {
			return nil, err
		}
		out = append(out, kept)
	}
	return out, nil
}

// Guard of a setting holding a provider of the profile, such as the provider of subagents: what a user types is kept as the id of the
// provider it names. One the profile has not got is refused. The words given are taken as they are
func (r Resolver) ProviderGuard(words ...string) config.Guard {
	check := func(cfg *config.Config, _ string, value any) error {
		return r.CheckProvider(cfg, value, words...)
	}
	return config.Guard{Check: check, Write: func(cfg *config.Config, key string, value any) (bool, error) {
		value = r.ProviderValue(cfg, value, words...)
		if err := check(cfg, key, value); err != nil {
			return false, err
		}
		return true, cfg.Set(key, value)
	}}
}

// Guard of a list of models, such as fallback models: every item a user types is kept as "<provider id>:<model>". An item that names
// no provider of the profile or no model is refused
func (r Resolver) ListGuard() config.Guard {
	return config.Guard{
		Check: func(cfg *config.Config, _ string, value any) error {
			_, err := r.CanonicalList(cfg, cfg.Expanded(value))
			return err
		},
		Write: func(cfg *config.Config, key string, value any) (bool, error) {
			kept, err := r.CanonicalList(cfg, value)
			if err != nil {
				return false, err
			}
			return true, cfg.Set(key, kept)
		},
	}
}

// Key of a target as two targets that reach the same model of the same provider at the same address share
func (t Target) Key() string {
	key := strings.ToLower(t.Provider) + "\x00" + t.Model
	if address := strings.TrimRight(strings.TrimSpace(t.BaseURL), "/"); address != "" {
		key += "\x00" + address
	}
	return key
}

// The target as one item of a list of models
func (t Target) String() string {
	return providerconfig.Pair(t.Provider, t.Model)
}
