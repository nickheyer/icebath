// Package target is where a piece of work runs: a provider of the profile by its id and a model of it, with how hard and how fast the
// model works and the models it falls back to; and the one resolver that turns a target into the provider and the route a request takes.
// The main model of a session, a mixture, a model shortcut, a helper model and a subagent are each a target
package target

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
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
}

// The target with each field it leaves empty taken from the other
func (t Target) Over(other Target) Target {
	if t.Provider == "" {
		t.Provider = other.Provider
		if t.Model == "" {
			t.Model = other.Model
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

// How the account of a route is read: for a request about to go out, or for a view that changes nothing
type Read func(instance provider.Instance, model string) (provider.Route, error)

// Reading for a request of no session under the context given: its account renewed when due, chosen as the provider's choice gives
func (r Resolver) Request(ctx context.Context) Read {
	return func(instance provider.Instance, model string) (provider.Route, error) {
		return r.Credentials.Route(ctx, instance, model, nil)
	}
}

// Reading for a request of a session under the context given: the session kept on the account its seat holds
func (r Resolver) Seated(ctx context.Context, seat *credentials.Seat) Read {
	return func(instance provider.Instance, model string) (provider.Route, error) {
		return r.Credentials.Route(ctx, instance, model, seat)
	}
}

// Reading for a view, everything read as it is kept, on the account of the name given while the provider's choice allows it
func (r Resolver) View(held string) Read {
	return func(instance provider.Instance, model string) (provider.Route, error) {
		viewed, err := r.Credentials.View(instance, model, held, nil)
		return viewed.Route, err
	}
}

// Reading for a view of a session, everything read as it is kept, on the account its seat holds on each provider
func (r Resolver) Viewed(seat *credentials.Seat) Read {
	return func(instance provider.Instance, model string) (provider.Route, error) {
		viewed, err := r.Credentials.View(instance, model, seat.AccountOn(instance.ID), nil)
		return viewed.Route, err
	}
}

// Instance and route of the target on the profile of cfg, the account read as read gives: a model naming one of the profile's shortcuts
// runs where the shortcut says; the provider by its id; the model given, else the provider's default model. An error a person reads when
// the target names no provider, the profile has no provider of the id, or the provider can't take the request
func (r Resolver) Resolve(cfg *config.Config, t Target, read Read) (provider.Instance, provider.Route, error) {
	return r.At(cfg, r.Expand(cfg, t), read)
}

// The target with a model naming one of the profile's shortcuts replaced by the shortcut's model, and its provider by the shortcut's when
// the shortcut names one
func (r Resolver) Expand(cfg *config.Config, t Target) Target {
	if shortcut, ok := r.Shortcut(cfg, t.Model); ok {
		t.Model = shortcut.Model
		if shortcut.Provider != "" {
			t.Provider = shortcut.Provider
		}
	}
	return t
}

// Instance and route of the target as it names them, its model taken as a model of the provider even where it is a shortcut's name
func (r Resolver) At(cfg *config.Config, t Target, read Read) (provider.Instance, provider.Route, error) {
	if strings.TrimSpace(t.Provider) == "" {
		return provider.Instance{}, provider.Route{}, errors.New("No provider is set. Pick one with /model.")
	}
	instance, ok := r.Providers.Instance(cfg, t.Provider)
	if !ok {
		return instance, provider.Route{}, fmt.Errorf("The profile %s has no provider %s. Add it in /providers, or pick another with /model.",
			cfg.Profile(), t.Provider)
	}
	model := strings.TrimSpace(t.Model)
	if model == "" && r.Models != nil {
		model = r.Models.DefaultModel(cfg, instance)
	}
	route, err := read(instance, model)
	return instance, route, err
}

// Shortcuts of the profile by name, each a target of a provider and a model; the provider empty for one that runs on the provider in effect
func (r Resolver) Shortcuts(cfg *config.Config) map[string]Target {
	return ReadShortcuts(cfg, r.Providers.ShortcutsKey())
}

// Shortcuts the settings keep under the key, by lowercased name, each a target of a provider and a model; one with no model left out
func ReadShortcuts(cfg *config.Config, key string) map[string]Target {
	if key == "" {
		return nil
	}
	table, _ := cfg.Get(key).(map[string]any)
	out := map[string]Target{}
	for _, name := range slices.Sorted(maps.Keys(table)) {
		entry, ok := table[name].(map[string]any)
		model := strings.TrimSpace(cast.ToString(entry[ShortcutModel]))
		if !ok || model == "" {
			continue
		}
		out[strings.ToLower(strings.TrimSpace(name))] = Target{Provider: strings.TrimSpace(cast.ToString(entry[ShortcutProvider])), Model: model}
	}
	return out
}

// Fields of a model shortcut, below its name
const (
	ShortcutModel    = "model"
	ShortcutProvider = "provider"
)

// The target a model naming one of the profile's shortcuts stands for; false for a model that names none
func (r Resolver) Shortcut(cfg *config.Config, model string) (Target, bool) {
	name := strings.ToLower(strings.TrimSpace(model))
	if name == "" {
		return Target{}, false
	}
	found, ok := r.Shortcuts(cfg)[name]
	return found, ok
}

// Provider and model of an item of a list of models, such as a fallback: the part before the first colon is a provider only when the profile
// has a provider of that id, so a model whose name holds a colon, such as qwen3:8b, stays whole
func (r Resolver) Split(cfg *config.Config, item string) (providerID, model string) {
	item = strings.TrimSpace(item)
	if before, after, ok := strings.Cut(item, ":"); ok {
		if _, known := r.Providers.Instance(cfg, before); known {
			return strings.ToLower(strings.TrimSpace(before)), strings.TrimSpace(after)
		}
	}
	return "", item
}

// Targets of the fallback list, each entry a provider of the profile and a model; an entry that names no provider of the profile or no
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

// Id of the provider the text a person typed names: an id of the profile's, else the first provider of the kind, or of the kind of the
// alias, it names; false for none
func (r Resolver) ProviderID(cfg *config.Config, text string) (string, bool) {
	instance, ok := r.Providers.Named(cfg, strings.TrimSpace(text))
	return instance.ID, ok
}

// An item of a list of models as the settings keep it, "<provider id>:<model>", from what a person typed: the part before the first colon
// names the provider by its id, its kind or an alias of its kind. An error a person reads when it names no provider of the profile or no
// model follows
func (r Resolver) Canonical(cfg *config.Config, item string) (string, error) {
	item = strings.TrimSpace(item)
	before, after, ok := strings.Cut(item, ":")
	if !ok {
		return "", fmt.Errorf("%s names no provider. Write it as <provider id>:<model>.", item)
	}
	id, found := r.ProviderID(cfg, before)
	if !found {
		return "", fmt.Errorf("The profile %s has no provider %s. Write the model as <provider id>:<model>.", cfg.Profile(), strings.TrimSpace(before))
	}
	model := strings.TrimSpace(after)
	if model == "" {
		return "", fmt.Errorf("%s names no model. Write it as <provider id>:<model>.", item)
	}
	return providerconfig.Pair(id, model), nil
}

// A value a person writes to a setting holding a provider, as the settings keep it: the id of the provider the text names, the words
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
// given, or nothing; a reference to a variable judged by what it names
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

// A list of models a person writes, as the settings keep it: every item "<provider id>:<model>", a reference to a variable as it is
// written; an error a person reads for an item that names no provider of the profile or no model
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

// Guard of a setting holding a provider of the profile, such as the provider of subagents: what a person types is kept as the id of the
// provider it names; one the profile has not got is refused. The words given are taken as they are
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

// Guard of a list of models, such as fallback models: every item a person types is kept as "<provider id>:<model>"; an item that names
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

// Key of a target as two targets that reach the same model of the same provider share
func (t Target) Key() string {
	return strings.ToLower(t.Provider) + "\x00" + t.Model
}

// The target as one item of a list of models
func (t Target) String() string {
	return providerconfig.Pair(t.Provider, t.Model)
}
