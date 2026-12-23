package server

import (
	"fmt"
	"maps"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	providerserver "github.com/lotekrelay/icebath/v2/internal/provider/server"
	providertarget "github.com/lotekrelay/icebath/v2/internal/provider/target"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// guard registers validation and normalization guards on agent settings keys.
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

// checkProvider validates that value resolves to a configured provider in the profile.
func (a *Agent) checkProvider(cfg *config.Config, _ string, value any) error {
	return providertarget.Resolver{Providers: a.providers}.CheckProvider(cfg, value)
}

// writeProvider normalizes the provider ID and clears any unlocked model when switching providers. A model read from a variable stays
// as written, since what the variable holds is not the user's text.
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
	model, _ := cfg.Stored(agentconfig.Model).(string)
	if cfg.Stored(agentconfig.Model) == nil || cfg.Lock(agentconfig.Model) != nil || config.Referencing(model) {
		return true, cfg.Set(key, value)
	}
	return true, cfg.SetAll(map[string]any{key: value, agentconfig.Model: nil})
}

// checkShortcut validates model shortcut names, models, providers, base URLs, and API key variable names.
func (a *Agent) checkShortcut(cfg *config.Config, key string, value any) error {
	for name, entry := range written(cfg, agentconfig.Aliases, key, value) {
		if entry == nil {
			continue
		}
		fields, ok := entry.(map[string]any)
		if !ok {
			return fmt.Errorf("Shortcut %s must be an object containing a model and its provider.", name)
		}
		// Expand variable references during validation while storing the unexpanded entry.
		raw := fields
		if read, ok := cfg.Expanded(fields).(map[string]any); ok {
			fields = read
		}
		if !config.Named(name) {
			return fmt.Errorf("A shortcut name may contain only lowercase letters, digits, hyphens, and underscores (for example, fast), not %s.", name)
		}
		if aliasField(fields[providertarget.ShortcutModel]) == "" {
			return fmt.Errorf("Shortcut %s requires a model.", name)
		}
		for field, value := range fields {
			text := aliasField(value)
			switch field {
			case providertarget.ShortcutModel, providertarget.ShortcutProvider, providertarget.ShortcutKey:
			case providertarget.ShortcutBase:
				origin := httpx.BaseOrigin(text)
				if text != "" && !config.Referencing(text) && (origin.Host == "" || origin.Scheme != "http" && origin.Scheme != "https") {
					return fmt.Errorf("Shortcut %s requires a URL starting with http:// or https://, not %s.", name,
						aliasField(raw[field]))
				}
			case providertarget.ShortcutKeyEnv:
				if text != "" && !config.Referencing(text) && !config.EnvName(text) {
					return fmt.Errorf("The key variable for shortcut %s must be an environment variable name such as BOX_API_KEY, not %s.",
						name, aliasField(raw[field]))
				}
			default:
				return fmt.Errorf("A shortcut supports only model, provider, base URL, API key, and key variable fields, not %s.", field)
			}
		}
		if err := a.checkProvider(cfg, key, fields[providertarget.ShortcutProvider]); err != nil {
			return err
		}
	}
	return nil
}

// writeShortcut canonicalizes the shortcut provider ID and clears stale route overrides when the provider changes.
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
	// Clear stale route-specific base URL and key when moving a shortcut to a new route.
	writes, note := providerserver.Rerouted(cfg, a.providers, agentconfig.Aliases, key, value)
	return note, true, cfg.SetAll(writes)
}

// checkMixture validates that mixture presets reference configured acting and adviser providers.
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

// writeMixture normalizes provider IDs and adviser targets in mixture presets before writing.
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

// rewritten applies change to each field in a full table, single entry, or single field write.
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

// checkPersonality validates custom personality names and ensures each defines instructions, tone, or style.
func checkPersonality(cfg *config.Config, key string, value any) error {
	for name, entry := range written(cfg, agentconfig.Personalities, key, value) {
		if entry == nil {
			continue
		}
		if agentprompt.Neutral(name) {
			return fmt.Errorf("%s is reserved and cannot be used as a custom personality name.", name)
		}
		if !config.Named(name) {
			return fmt.Errorf("A personality name may contain only lowercase letters, digits, hyphens, and underscores (for example, calm), not %s.", name)
		}
		if (agentprompt.Personality{Name: name, Definition: entry}).Instructions() == "" {
			return fmt.Errorf("Personality %s requires instructions, a tone, or a style.", name)
		}
	}
	return nil
}

// written returns the map of affected table entries after applying a table, entry, or field write.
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
