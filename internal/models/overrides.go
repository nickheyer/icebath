package models

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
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
	n, ok := config.Whole(raw)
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

// overrideFlag returns the ability an override states as Flag reads it, and warns once when it sets something else, which states nothing.
func (m *Models) overrideFlag(cfg *config.Config, override map[string]any, key string) (bool, bool) {
	raw, ok := override[key]
	if !ok || raw == nil {
		return false, false
	}
	if on, ok := Flag(raw); ok {
		return on, true
	}
	m.ignored(cfg, key, raw, "true or false")
	return false, false
}

// Flag returns the true or false an ability override states: a bool, the number 0 or 1, or the text true, yes, on, 1, false, no, off or
// 0 in any case. ok is false for any other value, which states nothing.
func Flag(raw any) (bool, bool) {
	switch v := raw.(type) {
	case bool:
		return v, true
	case int:
		return v == 1, v == 0 || v == 1
	case int64:
		return v == 1, v == 0 || v == 1
	case float64:
		return v == 1, v == 0 || v == 1
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "yes", "on", "1":
			return true, true
		case "false", "no", "off", "0":
			return false, true
		}
	}
	return false, false
}

// switches sets the facts an override switches for its model: cache markers in its requests, an answer it gives in its reasoning, the
// instructions sent to it as a developer message, and a reply cut at its output limit that ends with the finish reason stop.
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
	if on, ok := m.overrideSwitch(cfg, override, modelsconfig.OverrideStopCut); ok {
		facts.StopCut = provider.TriOf(on)
	}
}

// shape is what entries of the overrides state about a model's requests, each part from the nearest entry that states it validly
type shape struct {
	capField    string
	role        string
	cacheKey    *bool
	streamUsage *bool
	// unsupported is nil when no entry states it, and empty when the nearest entry that states it leaves nothing out
	unsupported []string
}

// shapeOf returns what one entry of the overrides states about its model's requests, a value a key does not take warned of once.
func (m *Models) shapeOf(cfg *config.Config, override map[string]any) shape {
	var s shape
	if raw := override[modelsconfig.OverrideCapField]; raw != nil {
		if field, _ := raw.(string); field == modelsconfig.CapTokens || field == modelsconfig.CapCompletion {
			s.capField = field
		} else {
			m.ignored(cfg, modelsconfig.OverrideCapField, raw, modelsconfig.CapTokens+" or "+modelsconfig.CapCompletion)
		}
	}
	if raw := override[modelsconfig.OverrideSystemRole]; raw != nil {
		if role, _ := raw.(string); role == modelsconfig.RoleSystem || role == modelsconfig.RoleDeveloper {
			s.role = role
		} else {
			m.ignored(cfg, modelsconfig.OverrideSystemRole, raw, modelsconfig.RoleSystem+" or "+modelsconfig.RoleDeveloper)
		}
	}
	if on, ok := m.overrideSwitch(cfg, override, modelsconfig.OverrideCacheKey); ok {
		s.cacheKey = &on
	}
	if on, ok := m.overrideSwitch(cfg, override, modelsconfig.OverrideStreamUsage); ok {
		s.streamUsage = &on
	}
	if raw := override[modelsconfig.OverrideUnsupported]; raw != nil {
		names, ok := Params(raw)
		if !ok {
			m.ignored(cfg, modelsconfig.OverrideUnsupported, raw, "a list of request parameter names")
			return s
		}
		s.unsupported = make([]string, 0, len(names))
		for _, name := range names {
			// The model and its messages are in every request, so a list that names them keeps the rest
			if name == "model" || name == "messages" {
				log.Debug().Str("parameter", name).Msg("A model override lists a parameter every request needs as unsupported, so it is still sent")
				continue
			}
			s.unsupported = append(s.unsupported, name)
		}
	}
	return s
}

// Params returns the names a list of unsupported request parameters holds, each trimmed. ok is false for anything but a list of names.
func Params(raw any) ([]string, bool) {
	var items []any
	switch list := raw.(type) {
	case []any:
		items = list
	case []string:
		for _, item := range list {
			items = append(items, item)
		}
	default:
		return nil, false
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		name, _ := item.(string)
		if name = strings.TrimSpace(name); name == "" {
			return nil, false
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names, true
}

// under returns the shape with each part it does not state taken from the shape of an entry farther from the model
func (s shape) under(other shape) shape {
	s.capField = cmp.Or(s.capField, other.capField)
	s.role = cmp.Or(s.role, other.role)
	if s.cacheKey == nil {
		s.cacheKey = other.cacheKey
	}
	if s.streamUsage == nil {
		s.streamUsage = other.streamUsage
	}
	if s.unsupported == nil {
		s.unsupported = other.unsupported
	}
	return s
}

// state writes the shape into the facts as remedies. A stated field or role also gets an empty remedy, which changes nothing and keeps a
// contrary remedy a refusal taught from undoing it; the parameters left out come last and win.
func (s shape) state(facts *provider.Facts) {
	switch s.capField {
	case modelsconfig.CapCompletion:
		facts.Refuse(modelsconfig.CapTokens, provider.Rename(modelsconfig.CapCompletion))
		facts.Refuse(modelsconfig.CapCompletion, "")
	case modelsconfig.CapTokens:
		facts.Refuse(modelsconfig.CapCompletion, provider.Rename(modelsconfig.CapTokens))
		facts.Refuse(modelsconfig.CapTokens, "")
	}
	switch s.role {
	case modelsconfig.RoleDeveloper:
		facts.Refuse(provider.RoleField(modelsconfig.RoleSystem), provider.UseValue(modelsconfig.RoleDeveloper))
		facts.Refuse(provider.RoleField(modelsconfig.RoleDeveloper), "")
	case modelsconfig.RoleSystem:
		facts.Refuse(provider.RoleField(modelsconfig.RoleDeveloper), provider.UseValue(modelsconfig.RoleSystem))
		facts.Refuse(provider.RoleField(modelsconfig.RoleSystem), "")
	}
	if s.role != "" && facts.DeveloperInstructions == provider.Unknown {
		facts.DeveloperInstructions = provider.TriOf(s.role == modelsconfig.RoleDeveloper)
	}
	if s.cacheKey != nil {
		facts.CacheKey = provider.TriOf(*s.cacheKey)
		if *s.cacheKey {
			facts.Refuse(modelsconfig.OverrideCacheKey, "")
		} else {
			facts.Refuse(modelsconfig.OverrideCacheKey, provider.RemedyDrop)
		}
	}
	if s.streamUsage != nil && !*s.streamUsage {
		facts.Refuse("stream_options", provider.RemedyDrop)
	}
	for _, name := range s.unsupported {
		facts.Refuse(name, provider.RemedyDrop)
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
