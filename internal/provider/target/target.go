// Package target defines model execution targets and resolves them to provider instances and routes.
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Target identifies a model execution target. Empty fields fall back to defaults from the enclosing context.
type Target struct {
	// Configured provider ID.
	Provider string
	Model    string
	// Reasoning effort and speed tier values.
	Effort string
	Speed  string
	// Fallback targets in "<provider id>:<model>" format.
	Fallbacks []string
	// Optional custom base URL, API key, and key environment variable (preserving ${NAME} references).
	BaseURL, APIKey, KeyEnv string
}

// Over fills empty fields in t from other, keeping base URL and keys tied to the chosen provider.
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

// Resolver resolves Targets against configured providers, credentials, and models.
type Resolver struct {
	Providers   *provider.Registry
	Credentials *credentials.Registry
	Models      *models.Models
}

// Read controls whether route resolution performs token refreshes (Request/Seated) or reads cached state only (View/Viewed).
type Read struct {
	credentials *credentials.Registry
	ctx         context.Context
	// True for live requests (may refresh tokens); false for read-only views.
	request bool
	// Session seat pinning an account per provider, or held account name when unseated.
	seat *credentials.Seat
	held string
}

// Request returns a Read for an unseated live request under ctx.
func (r Resolver) Request(ctx context.Context) Read {
	return Read{credentials: r.Credentials, ctx: ctx, request: true}
}

// Seated returns a Read for a live request pinned to seat under ctx.
func (r Resolver) Seated(ctx context.Context, seat *credentials.Seat) Read {
	return Read{credentials: r.Credentials, ctx: ctx, request: true, seat: seat}
}

// View returns a read-only Read preferring the held account when allowed.
func (r Resolver) View(held string) Read {
	return Read{credentials: r.Credentials, ctx: context.Background(), held: held}
}

// Viewed returns a read-only Read pinned to seat.
func (r Resolver) Viewed(seat *credentials.Seat) Read {
	return Read{credentials: r.Credentials, ctx: context.Background(), seat: seat}
}

// filled populates missing defaults from r.
func (g Read) filled(r Resolver) Read {
	if g.credentials == nil {
		g.credentials = r.Credentials
	}
	if g.ctx == nil {
		g.ctx = context.Background()
	}
	return g
}

// Route resolves the route for model on instance according to g's mode and seat.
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

// loose resolves a route without pinning or updating any session seat.
func (g Read) loose(instance provider.Instance, model string) (provider.Route, error) {
	g.seat, g.held = nil, ""
	return g.Route(instance, model)
}

// direct resolves a route to an explicit address and optional key.
func (g Read) direct(instance provider.Instance, model, address, key string) (provider.Route, error) {
	return g.credentials.Direct(g.ctx, instance, model, address, key, g.request)
}

// key returns the API key for route, minting a fresh token if g is a live request.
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

// Resolve expands any model shortcut and resolves the resulting Target to a provider instance and route.
func (r Resolver) Resolve(cfg *config.Config, t Target, read Read) (provider.Instance, provider.Route, error) {
	return r.At(cfg, r.Expand(cfg, t), read)
}

// Expand substitutes a matching model shortcut's model, provider, base URL, and key into t.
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

// At resolves t directly (without shortcut expansion) to a provider instance and route.
// Disabled providers fail with *provider.Disabled.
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
		return instance, provider.Route{}, fmt.Errorf("Profile %s has no provider %s. Add it in /providers, or pick another with /model.",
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
		// Reuse the provider's own credentials when targeting the same origin.
		route, err := read.Route(at, model)
		return at, route, err
	}
	if key == "" {
		key = r.lent(cfg, instance, model, written, address, read)
	}
	// Pass the original instance addresses so Direct validates credentials against the provider's origin.
	kept := at
	kept.Spec.BaseURL, kept.Address = instance.Spec.BaseURL, instance.Address
	route, err := read.direct(kept, model, written, key)
	return at, route, err
}

// ownAddress returns the provider's configured base URL, preserving variable references when unchanged.
func ownAddress(cfg *config.Config, instance provider.Instance) string {
	read := strings.TrimRight(strings.TrimSpace(instance.Spec.BaseURL), "/")
	written := strings.TrimSpace(instance.Address.As)
	if written != "" && strings.TrimRight(strings.TrimSpace(cast.ToString(cfg.Expanded(written))), "/") == read {
		return written
	}
	return read
}

// ownKey returns the target's explicit API key or env var value, returning empty if an API key reference is unset.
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

// checkAddress validates a target's custom base URL.
func checkAddress(written, address string) error {
	if config.Referencing(address) {
		return fmt.Errorf("The model shortcut address %s references an unset variable. Set the variable or update the shortcut address.", written)
	}
	if origin := httpx.BaseOrigin(address); origin.Host == "" || origin.Scheme != "http" && origin.Scheme != "https" {
		return fmt.Errorf("The model shortcut address %s is not a valid HTTP/HTTPS URL. Provide an address starting with http:// or https://.", written)
	}
	return nil
}

// server returns the first configured custom-address provider.
func (r Resolver) server(cfg *config.Config) (provider.Instance, bool) {
	for _, instance := range r.Providers.Instances(cfg) {
		if instance.Own && instance.Known {
			return instance, true
		}
	}
	return provider.Instance{}, false
}

// moved returns a copy of instance configured for the target's custom base URL.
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

// lent searches other providers or external host credentials for an API key matching address.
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

// owns reports whether the provider's fixed-address kind owns the host of address.
func (r Resolver) owns(instance provider.Instance, address string) bool {
	kind, ok := r.Providers.Spec(instance.Spec.Name)
	return ok && !instance.Own && !kind.Own() && kind.Owns(address)
}

// outside returns a copy of instance stripped of managed accounts.
func outside(instance provider.Instance) provider.Instance {
	instance.Accounts, instance.Account, instance.Pinned, instance.Rotate = nil, "", false, false
	return instance
}

// reuses reports whether credentials for base may be reused for address (exact match or same HTTPS/loopback origin).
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

// Shortcuts returns the profile's configured model shortcuts.
func (r Resolver) Shortcuts(cfg *config.Config) map[string]Target {
	return ReadShortcuts(cfg, r.Providers.ShortcutsKey())
}

// ReadShortcuts parses model shortcuts under key, preserving raw base URL and key variable references.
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

// field returns a trimmed string value from a shortcut map.
func field(entry map[string]any, key string) string {
	return strings.TrimSpace(cast.ToString(entry[key]))
}

// Shortcut entry field names.
const (
	ShortcutModel    = "model"
	ShortcutProvider = "provider"
	ShortcutBase     = "base_url"
	ShortcutKey      = "api_key"
	ShortcutKeyEnv   = "key_env"
)

// Shortcut returns the Target matching a model shortcut name, or false if none matches.
func (r Resolver) Shortcut(cfg *config.Config, model string) (Target, bool) {
	name := strings.ToLower(strings.TrimSpace(model))
	if name == "" {
		return Target{}, false
	}
	found, ok := r.Shortcuts(cfg)[name]
	return found, ok
}

// Split separates "<provider>:<model>" when the prefix matches a configured provider ID.
func (r Resolver) Split(cfg *config.Config, item string) (providerID, model string) {
	item = strings.TrimSpace(item)
	if before, after, ok := strings.Cut(item, ":"); ok {
		if _, known := r.Providers.Instance(cfg, before); known {
			return strings.ToLower(strings.TrimSpace(before)), strings.TrimSpace(after)
		}
	}
	return "", item
}

// Fallbacks parses fallback model entries into Targets, skipping entries missing a provider or model.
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

// ProviderID resolves a provider name, kind, or alias to a configured provider ID.
func (r Resolver) ProviderID(cfg *config.Config, text string) (string, bool) {
	instance, ok := r.Providers.Named(cfg, strings.TrimSpace(text))
	return instance.ID, ok
}

// Canonical normalizes a "<provider>:<model>" entry to "<provider id>:<model>".
func (r Resolver) Canonical(cfg *config.Config, item string) (string, error) {
	item = strings.TrimSpace(item)
	before, after, ok := strings.Cut(item, ":")
	if !ok {
		return "", fmt.Errorf("%s is missing a provider. Write it as <provider id>:<model>.", item)
	}
	id, found := r.ProviderID(cfg, before)
	if !found {
		return "", fmt.Errorf("Profile %s has no provider %s. Write the model as <provider id>:<model>.", cfg.Profile(), strings.TrimSpace(before))
	}
	model := strings.TrimSpace(after)
	if model == "" {
		return "", fmt.Errorf("%s is missing a model. Write it as <provider id>:<model>.", item)
	}
	return providerconfig.Pair(id, model), nil
}

// ProviderValue resolves a provider setting value to its configured ID while preserving variable references and special keywords.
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

// CheckProvider validates a provider setting value against configured providers and allowed keywords.
func (r Resolver) CheckProvider(cfg *config.Config, value any, words ...string) error {
	text, _ := cfg.Expanded(value).(string)
	if text = strings.TrimSpace(text); text == "" || slices.Contains(words, text) {
		return nil
	}
	if _, ok := r.Providers.Instance(cfg, text); ok {
		return nil
	}
	return fmt.Errorf("Profile %s has no provider %s. Add it in /providers.", cfg.Profile(), text)
}

// CanonicalList normalizes a list of "<provider>:<model>" entries while preserving variable references.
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

// ProviderGuard returns a config guard that resolves and validates provider-valued settings.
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

// ListGuard returns a config guard that normalizes and validates lists of "<provider>:<model>" entries.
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

// Key returns a unique deduplication key for t.
func (t Target) Key() string {
	key := strings.ToLower(t.Provider) + "\x00" + t.Model
	if address := strings.TrimRight(strings.TrimSpace(t.BaseURL), "/"); address != "" {
		key += "\x00" + address
	}
	return key
}

// String formats t as "<provider>:<model>".
func (t Target) String() string {
	return providerconfig.Pair(t.Provider, t.Model)
}
