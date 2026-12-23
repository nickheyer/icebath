package provider

import (
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// ParseEffort parses a reasoning effort setting value. It returns "none" for disabled states ("none", "false", "disabled", false, or
// {enabled: false}), a lowercase Ladder level, or a custom effort string from {enabled: true, effort: x}.
func ParseEffort(value any) (string, bool) {
	switch held := value.(type) {
	case nil:
		return "", false
	case bool:
		if held {
			return "", false
		}
		return "none", true
	case map[string]any:
		if enabled, ok := held["enabled"]; ok && enabled == false {
			return "none", true
		}
		if !config.Truthy(held["effort"]) {
			return "", false
		}
		effort := strings.TrimSpace(cast.ToString(held["effort"]))
		return effort, effort != ""
	}
	switch text := strings.ToLower(strings.TrimSpace(cast.ToString(value))); {
	case text == "none" || text == "false" || text == "disabled":
		return "none", true
	case Rung(text) >= 0:
		return text, true
	}
	return "", false
}

// LadderOptions returns config options for every effort level in Ladder, from "none" to "ultra".
func LadderOptions() []config.Option {
	options := make([]config.Option, 0, len(Ladder))
	for _, effort := range Ladder {
		options = append(options, config.Option{Value: effort, Title: EffortTitle(effort)})
	}
	return options
}

// EffortTitle returns the display label for an effort level.
func EffortTitle(effort string) string {
	if title := effortTitles()[effort]; title != "" {
		return title
	}
	if effort == "" {
		return ""
	}
	return strings.ToUpper(effort[:1]) + effort[1:]
}

// Overridden returns the matching per-model effort override for model, or false if none parses. Keys are checked in order (listed order,
// then sorted) by exact ID, case-insensitive ID, and trailing segment after the last slash.
func Overridden(model string, overrides map[string]any, order []string) (string, bool) {
	_, effort, ok := OverriddenBy(model, overrides, order)
	return effort, ok
}

// OverriddenBy returns the matching override key and parsed effort for model, or false if none matches.
func OverriddenBy(model string, overrides map[string]any, order []string) (string, string, bool) {
	model = strings.TrimSpace(model)
	if model == "" || len(overrides) == 0 {
		return "", "", false
	}
	keys := make([]string, 0, len(overrides))
	for _, key := range order {
		if _, ok := overrides[key]; ok && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	rest := make([]string, 0, len(overrides))
	for key := range overrides {
		if !slices.Contains(keys, key) {
			rest = append(rest, key)
		}
	}
	slices.Sort(rest)
	keys = append(keys, rest...)
	tests := []func(key string) bool{
		func(key string) bool { return strings.TrimSpace(key) == model },
		func(key string) bool { return strings.EqualFold(strings.TrimSpace(key), model) },
		func(key string) bool { return strings.EqualFold(lastName(key), lastName(model)) },
	}
	for _, names := range tests {
		for _, key := range keys {
			if !names(key) {
				continue
			}
			if effort, ok := ParseEffort(overrides[key]); ok {
				return key, effort, true
			}
		}
	}
	return "", "", false
}

// lastName returns the part of a model id after its last slash.
func lastName(model string) string {
	model = strings.TrimSpace(model)
	return model[strings.LastIndex(model, "/")+1:]
}

// Effortful is implemented by registrants that declare profile-level effort and per-model override config keys.
type Effortful interface {
	EffortKeys() (effort, overrides string)
}

// EffortKeys returns the profile effort key and per-model override key from the first registered Effortful registrant.
func (r *Registry) EffortKeys() (effort, overrides string, ok bool) {
	if r == nil {
		return "", "", false
	}
	for _, registrant := range r.leaves() {
		if owner, owns := registrant.(Effortful); owns {
			effort, overrides = owner.EffortKeys()
			return effort, overrides, true
		}
	}
	return "", "", false
}

// Overridden returns the configured per-model effort override for model, or false if none is set.
func (r *Registry) Overridden(cfg *config.Config, model string) (string, bool) {
	_, key, ok := r.EffortKeys()
	if !ok || key == "" {
		return "", false
	}
	table, _ := cfg.Get(key).(map[string]any)
	return Overridden(model, table, cfg.Order(key))
}

// EffortOf returns the reasoning effort for model: its per-model override if set, otherwise the profile default. Returns false when
// neither is configured.
func (r *Registry) EffortOf(cfg *config.Config, model string) (string, bool) {
	if effort, ok := r.Overridden(cfg, model); ok {
		return effort, true
	}
	key, _, ok := r.EffortKeys()
	if !ok || key == "" {
		return "", false
	}
	return ParseEffort(cfg.Get(key))
}
