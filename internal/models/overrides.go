package models

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// section returns the overrides for the route's provider, under its id in the profile only, so a setting for one provider never applies to
// another of the same kind.
func (m *Models) section(cfg *config.Config, route provider.Route) map[string]any {
	overrides, _ := cfg.Get(modelsconfig.Overrides).(map[string]any)
	if len(overrides) == 0 || route.Provider == "" {
		return nil
	}
	section, _ := overrides[strings.ToLower(route.Provider)].(map[string]any)
	return section
}

// explicit returns the override for the route's model by its id, matched exactly and then regardless of case.
func (m *Models) explicit(cfg *config.Config, route provider.Route) map[string]any {
	section := m.section(cfg, route)
	if section == nil || strings.TrimSpace(route.Model) == "" {
		return nil
	}
	if entry, ok := section[route.Model].(map[string]any); ok {
		return entry
	}
	for _, id := range slices.Sorted(maps.Keys(section)) {
		if id != modelsconfig.EveryModel && strings.EqualFold(id, route.Model) {
			if entry, ok := section[id].(map[string]any); ok {
				return entry
			}
		}
	}
	return nil
}

// every returns the override for every model of the route's provider, its _default, which the model's own override sets over.
func (m *Models) every(cfg *config.Config, route provider.Route) map[string]any {
	entry, _ := m.section(cfg, route)[modelsconfig.EveryModel].(map[string]any)
	return entry
}

// fallback returns the _default override for every provider, which fills in for a model that no source knows and its provider's overrides
// do not mention.
func (m *Models) fallback(cfg *config.Config) map[string]any {
	overrides, _ := cfg.Get(modelsconfig.Overrides).(map[string]any)
	entry, _ := overrides[modelsconfig.EveryModel].(map[string]any)
	return entry
}

// overrideInt returns the positive whole number an override sets, and warns once when it sets something else.
func (m *Models) overrideInt(cfg *config.Config, override map[string]any, key string) (int, bool) {
	raw, ok := override[key]
	if !ok || raw == nil {
		return 0, false
	}
	n, ok := whole(raw)
	if ok && n > 0 {
		return n, true
	}
	m.ignored(cfg, key, raw, "a positive integer")
	return 0, false
}

// overrideSwitch returns the true or false an override sets, and warns once when it sets something else.
func (m *Models) overrideSwitch(cfg *config.Config, override map[string]any, key string) (bool, bool) {
	raw, ok := override[key]
	if !ok || raw == nil {
		return false, false
	}
	if on, ok := raw.(bool); ok {
		return on, true
	}
	m.ignored(cfg, key, raw, "true or false")
	return false, false
}

// switches sets the facts an override switches for its model: cache markers in its requests, an answer it gives in its reasoning, and the
// instructions sent to it as a developer message.
func (m *Models) switches(cfg *config.Config, override map[string]any, facts *provider.Facts) {
	if on, ok := m.overrideSwitch(cfg, override, modelsconfig.OverrideCaching); ok {
		facts.Caching = provider.TriOf(on)
	}
	if on, ok := m.overrideSwitch(cfg, override, modelsconfig.OverrideAnswer); ok {
		if facts.Extra == nil {
			facts.Extra = map[string]any{}
		}
		facts.Extra[modelsconfig.OverrideAnswer] = on
	}
	if on, ok := m.overrideSwitch(cfg, override, modelsconfig.OverrideDeveloper); ok {
		facts.DeveloperInstructions = provider.TriOf(on)
	}
}

// ignored warns once for each value an override sets under a key that the key does not take.
func (m *Models) ignored(cfg *config.Config, key string, raw any, expected string) {
	s := m.of(cfg)
	shown := fmt.Sprintf("%#v", writtenOverride(cfg, key, raw))
	s.mu.Lock()
	first := !s.warned[key+"\x00"+shown]
	s.warned[key+"\x00"+shown] = true
	s.mu.Unlock()
	if first {
		log.Warn().Msgf("model_overrides: ignoring invalid %s value %s (expected %s)", key, shown, expected)
	}
}

// Value of a field of the overrides as the user wrote it, every ${NAME} kept: the first field under the key, in the order of the names on
// the way to it, that reads as the value. The value itself where none does, as for a field a kind declares
func writtenOverride(cfg *config.Config, key string, raw any) any {
	read := fmt.Sprintf("%#v", raw)
	var walk func(value any) (any, bool)
	walk = func(value any) (any, bool) {
		table, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		for _, name := range slices.Sorted(maps.Keys(table)) {
			if name == key && fmt.Sprintf("%#v", cfg.Expanded(table[name])) == read {
				return table[name], true
			}
			if found, ok := walk(table[name]); ok {
				return found, true
			}
		}
		return nil, false
	}
	if found, ok := walk(cfg.Written(modelsconfig.Overrides)); ok {
		return found
	}
	return raw
}

// Whole number of a setting's value: a number, or text holding one
func whole(raw any) (int, bool) {
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	}
	return 0, false
}

// text returns a decoded value's text. It is empty when the value is not text.
func text(v any) string {
	s, _ := v.(string)
	return s
}

// texts returns the texts of a decoded list. It is nil when the value is not a list.
func texts(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		out = append(out, fmt.Sprint(item))
	}
	return out
}
