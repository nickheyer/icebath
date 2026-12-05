package provider

import (
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Effort a value of the settings names: none for thinking turned off (none, false, disabled, or an entry {enabled: false}), a level of the
// ladder in lower case, or the effort of an entry {enabled: true, effort: x} as written, which passes a tier a provider names its own way;
// false for nothing, true, an empty entry or a word that is no level. Alpha's rule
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

// Choices of a setting that names an effort of any level of the ladder, ultra among them, for a model whose provider takes it: thinking
// turned off, then each level from the least
func LadderOptions() []config.Option {
	options := make([]config.Option, 0, len(Ladder))
	for _, effort := range Ladder {
		options = append(options, config.Option{Value: effort, Title: EffortTitle(effort)})
	}
	return options
}

// Name of an effort as a user reads it, the one list of their names every page and text reads
func EffortTitle(effort string) string {
	if title := effortTitles[effort]; title != "" {
		return title
	}
	if effort == "" {
		return ""
	}
	return strings.ToUpper(effort[:1]) + effort[1:]
}

// Overridden returns the effort that the per-model overrides give the model, false when none names it with an effort that parses. A key
// names the model when it is the model's id, when it is the id in another case, and when the name after its last slash is the name after
// the model's last slash, so a key written with or without the provider's prefix names the same model. Each test runs over the keys in the
// order the settings write them, the rest by name, and a value that does not parse gives way to the next key.
func Overridden(model string, overrides map[string]any, order []string) (string, bool) {
	_, effort, ok := OverriddenBy(model, overrides, order)
	return effort, ok
}

// OverriddenBy returns the entry of the per-model overrides that gives the model its effort, as Overridden finds it, with the effort. false
// when none does.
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

// Registrant that owns the settings of the effort a profile's model thinks with, the agent: the key of the profile's one effort and of the
// table of efforts by model, which a feature with no effort of its own follows, such as a helper task
type Effortful interface {
	EffortKeys() (effort, overrides string)
}

// Keys of the settings of the profile's effort and of its efforts by model, as the registrant owning them declares them, those of the
// registries nested in this one included. false when none does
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

// Effort the per-model overrides of the profile of the settings give the model, false when they give none
func (r *Registry) Overridden(cfg *config.Config, model string) (string, bool) {
	_, key, ok := r.EffortKeys()
	if !ok || key == "" {
		return "", false
	}
	table, _ := cfg.Get(key).(map[string]any)
	return Overridden(model, table, cfg.Order(key))
}

// EffortOf returns the reasoning effort for a profile model without its own effort setting: the per-model override, otherwise the
// profile's single effort. It returns false when neither sets an effort.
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
