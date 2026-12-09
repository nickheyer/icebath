package server

import (
	"fmt"
	"maps"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	providerserver "github.com/nickheyer/icebath/v2/internal/provider/server"
	providertarget "github.com/nickheyer/icebath/v2/internal/provider/target"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Takes every write a user asks for of the settings of the agent that must be kept whole or name a provider: the provider of new
// sessions with its model, the provider of subagents, the fallback models of both, a model shortcut, which is nothing without its model, a
// mixture, and a personality, which is nothing without what it tells the agent. A provider a user types by its kind or an alias is kept
// by its id. The pages, the settings search and icebath config all write through it
func (a *Agent) guard(cfg *config.Config) {
	resolver := providertarget.Resolver{Providers: a.providers}
	cfg.Guard(agentconfig.Provider, config.Guard{Check: a.checkProvider, Write: a.writeProvider})
	cfg.Guard(agentconfig.Fallbacks, resolver.ListGuard())
	cfg.Guard(delegationconfig.Provider, resolver.ProviderGuard())
	cfg.Guard(delegationconfig.Fallbacks, resolver.ListGuard())
	cfg.Guard(agentconfig.Aliases, config.Guard{Check: a.checkShortcut, Noted: a.writeShortcut})
	cfg.Guard(agentconfig.MixturePresets, config.Guard{Check: a.checkMixture, Write: a.writeMixture})
	cfg.Guard(agentconfig.Personalities, config.Guard{Check: checkPersonality})
}

// Refusal of a provider the profile has not got
func (a *Agent) checkProvider(cfg *config.Config, _ string, value any) error {
	return providertarget.Resolver{Providers: a.providers}.CheckProvider(cfg, value)
}

// A provider changed alone takes its own default model: the model kept beside it was one of the provider before, so both go in one write.
// The provider a user types by its kind or an alias is kept by its id
func (a *Agent) writeProvider(cfg *config.Config, key string, value any) (bool, error) {
	value = providertarget.Resolver{Providers: a.providers}.ProviderValue(cfg, value)
	if err := a.checkProvider(cfg, key, value); err != nil {
		return false, err
	}
	was, _ := cfg.Stored(key).(string)
	now, _ := value.(string)
	if strings.TrimSpace(was) == strings.TrimSpace(now) {
		return true, nil
	}
	if cfg.Stored(agentconfig.Model) == nil || cfg.Lock(agentconfig.Model) != nil {
		return true, cfg.Set(key, value)
	}
	return true, cfg.SetAll(map[string]any{key: value, agentconfig.Model: nil})
}

// Refusal of a model shortcut a write would leave without its model, with a name a key can't hold, a provider the profile has not got, an
// address that is no web address, a key variable that names no variable, or a field a shortcut has not got
func (a *Agent) checkShortcut(cfg *config.Config, key string, value any) error {
	for name, entry := range written(cfg, agentconfig.Aliases, key, value) {
		if entry == nil {
			continue
		}
		fields, ok := entry.(map[string]any)
		if !ok {
			return fmt.Errorf("The shortcut %s must be a set of named values: a model, and the provider it runs on.", name)
		}
		// An entry is kept as it is written, a reference to a variable in it standing for what the variable holds when it is read: it is
		// judged by what it comes to then, so a provider given by a variable is taken as the provider it names
		raw := fields
		if read, ok := cfg.Expanded(fields).(map[string]any); ok {
			fields = read
		}
		if !config.Named(name) {
			return fmt.Errorf("A shortcut name can only contain lower case letters, digits, - and _, such as fast, not %s.", name)
		}
		if aliasField(fields[providertarget.ShortcutModel]) == "" {
			return fmt.Errorf("The shortcut %s needs a model.", name)
		}
		for field, value := range fields {
			text := aliasField(value)
			switch field {
			case providertarget.ShortcutModel, providertarget.ShortcutProvider, providertarget.ShortcutKey:
			case providertarget.ShortcutBase:
				origin := httpx.BaseOrigin(text)
				if text != "" && !config.Referencing(text) && (origin.Host == "" || origin.Scheme != "http" && origin.Scheme != "https") {
					return fmt.Errorf("The shortcut %s needs an address that starts with http:// or https://, not %s.", name,
						aliasField(raw[field]))
				}
			case providertarget.ShortcutKeyEnv:
				if text != "" && !config.Referencing(text) && !config.EnvName(text) {
					return fmt.Errorf("The key variable of the shortcut %s must be the name of a variable, such as BOX_API_KEY, not %s.",
						name, aliasField(raw[field]))
				}
			default:
				return fmt.Errorf("A shortcut has a model, its provider, an address, an API key and a key variable, not %s.", field)
			}
		}
		if err := a.checkProvider(cfg, key, fields[providertarget.ShortcutProvider]); err != nil {
			return err
		}
	}
	return nil
}

// Keeps a model shortcut with the provider a user typed by its kind or an alias kept by its id. A shortcut moved to another route
// leaves behind the address and key that belonged to the old one, which the note says
func (a *Agent) writeShortcut(cfg *config.Config, key string, value any) (string, bool, error) {
	resolver := providertarget.Resolver{Providers: a.providers}
	value = rewritten(agentconfig.Aliases, key, value, func(field string, v any) any {
		if field == providertarget.ShortcutProvider {
			return resolver.ProviderValue(cfg, v)
		}
		return v
	})
	if err := a.checkShortcut(cfg, key, value); err != nil {
		return "", false, err
	}
	// A shortcut moved to another route leaves the old route's address and key behind: the one rule of the route guard
	writes, note := providerserver.Rerouted(cfg, a.providers, agentconfig.Aliases, key, value)
	return note, true, cfg.SetAll(writes)
}

// Refusal of a mixture whose acting provider the profile has not got, or one of whose advisers names no provider of the profile
func (a *Agent) checkMixture(cfg *config.Config, key string, value any) error {
	resolver := providertarget.Resolver{Providers: a.providers}
	for _, entry := range written(cfg, agentconfig.MixturePresets, key, value) {
		fields, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if read, ok := cfg.Expanded(fields).(map[string]any); ok {
			fields = read
		}
		if err := resolver.CheckProvider(cfg, fields[agentconfig.MixProvider]); err != nil {
			return err
		}
		if _, err := resolver.CanonicalList(cfg, fields[agentconfig.MixAdvisers]); err != nil {
			return err
		}
	}
	return nil
}

// Keeps a mixture with its acting provider by its id and each adviser as "<provider id>:<model>", whatever a user typed for them
func (a *Agent) writeMixture(cfg *config.Config, key string, value any) (bool, error) {
	resolver := providertarget.Resolver{Providers: a.providers}
	var failed error
	value = rewritten(agentconfig.MixturePresets, key, value, func(field string, v any) any {
		switch field {
		case agentconfig.MixProvider:
			return resolver.ProviderValue(cfg, v)
		case agentconfig.MixAdvisers:
			kept, err := resolver.CanonicalList(cfg, v)
			if err != nil {
				failed = err
				return v
			}
			return kept
		}
		return v
	})
	if failed != nil {
		return false, failed
	}
	if err := a.checkMixture(cfg, key, value); err != nil {
		return false, err
	}
	return true, cfg.Set(key, value)
}

// The value a write of the key into the table of named entries carries, each field of each entry it holds passed through change: the
// whole table, one entry, or one field of an entry
func rewritten(table, key string, value any, change func(field string, value any) any) any {
	rest, _ := strings.CutPrefix(key, table)
	rest = strings.TrimPrefix(rest, ".")
	fields := func(entry any) any {
		kept, ok := entry.(map[string]any)
		if !ok {
			return entry
		}
		out := maps.Clone(kept)
		for field, v := range out {
			out[field] = change(field, v)
		}
		return out
	}
	if rest == "" {
		entries, ok := value.(map[string]any)
		if !ok {
			return value
		}
		out := maps.Clone(entries)
		for name, entry := range out {
			out[name] = fields(entry)
		}
		return out
	}
	if _, field, ok := strings.Cut(rest, "."); ok {
		return change(field, value)
	}
	return fields(value)
}

// Refusal of a personality a write would leave telling the agent nothing, or with a name that means no personality or that a key can't hold
func checkPersonality(cfg *config.Config, key string, value any) error {
	for name, entry := range written(cfg, agentconfig.Personalities, key, value) {
		if entry == nil {
			continue
		}
		if agentprompt.Neutral(name) {
			return fmt.Errorf("%s is reserved, so a custom personality can't use that name.", name)
		}
		if !config.Named(name) {
			return fmt.Errorf("A personality name can only contain lower case letters, digits, - and _, such as calm, not %s.", name)
		}
		if (agentprompt.Personality{Name: name, Definition: entry}).Instructions() == "" {
			return fmt.Errorf("The personality %s needs instructions, a tone or a style.", name)
		}
	}
	return nil
}

// Entries of a table that a write of the key leaves changed, by name, nil for one removed: every entry of the whole table written, the one
// entry written, or the entry one field of it is written into
func written(cfg *config.Config, table, key string, value any) map[string]any {
	rest, _ := strings.CutPrefix(key, table)
	rest = strings.TrimPrefix(rest, ".")
	if rest == "" {
		entries, _ := value.(map[string]any)
		out := map[string]any{}
		held, _ := cfg.Stored(table).(map[string]any)
		for name := range held {
			out[name] = nil
		}
		maps.Copy(out, entries)
		return out
	}
	name, field, ok := strings.Cut(rest, ".")
	if !ok {
		return map[string]any{name: value}
	}
	entry, _ := cfg.Stored(table + "." + name).(map[string]any)
	entry = maps.Clone(entry)
	if entry == nil {
		entry = map[string]any{}
	}
	if value == nil {
		delete(entry, field)
	} else {
		entry[field] = value
	}
	return map[string]any{name: entry}
}
