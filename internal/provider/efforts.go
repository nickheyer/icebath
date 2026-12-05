package provider

import (
	"regexp"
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

var (
	digitDashDigit = regexp.MustCompile(`(\p{Nd})-(\p{Nd})`)
	digitDotDigit  = regexp.MustCompile(`(\p{Nd})\.(\p{Nd})`)
	// A date stamp a provider puts after a model's name, such as -20251101, -2025-11-01 or @20251101
	dateStamp = regexp.MustCompile(`[-@](\d{8}|\d{4}-\d{2}-\d{2})$`)
	// Vendors a bare model id may be written behind, and the routers a vendor/model id may be written behind. Alpha's lists
	vendorPrefixes = []string{"anthropic", "openai", "google", "openrouter", "groq", "mistral", "xai", "cohere", "perplexity", "together",
		"fireworks", "deepseek"}
	routerPrefixes = []string{"openrouter", "opencode", "fireworks", "groq", "together"}
)

// Spellings of a model id an override may be written as, the id itself first and each once, in order: dots and dashes swapped whole and
// between digits, the name after the last slash and the id after the first, each bare one behind a vendor and each vendor/model behind a
// router. Alpha's variants
func spellings(model string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(values ...string) {
		for _, v := range values {
			if v != "" && !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	dashToDot := func(s string) string { return digitDashDigit.ReplaceAllString(s, "$1.$2") }
	dotToDash := func(s string) string { return digitDotDigit.ReplaceAllString(s, "$1-$2") }
	derived := func(s string) {
		dashed, dotted := strings.ReplaceAll(s, ".", "-"), strings.ReplaceAll(s, "-", ".")
		add(s, dashed, dotted, dashToDot(s), dotToDash(s), dashToDot(dashed), dotToDash(dotted))
	}
	derived(model)
	parts := strings.Split(model, "/")
	if len(parts) >= 2 {
		derived(parts[len(parts)-1])
	}
	if len(parts) >= 3 {
		derived(strings.Join(parts[1:], "/"))
	}
	for _, v := range slices.Clone(out) {
		if !strings.Contains(v, "/") {
			for _, vendor := range vendorPrefixes {
				add(vendor + "/" + v)
			}
		}
	}
	for _, v := range slices.Clone(out) {
		if strings.Count(v, "/") == 1 {
			for _, router := range routerPrefixes {
				add(router + "/" + v)
			}
		}
	}
	return out
}

// The id as the loose match reads it: lower case, a date stamp after it dropped
func loosened(model string) string {
	return dateStamp.ReplaceAllString(strings.ToLower(strings.TrimSpace(model)), "")
}

// Effort the per-model overrides give the model, an entry of the table named by any spelling of its id, as ParseEffort reads it; false
// when none names it with an effort that parses. Alpha's matching first: the spellings of the id in their order, then the keys that hold
// a slash in the order the settings write them, each by the spellings of the name after its last slash and of what follows its first;
// a value that does not parse gives way to the next match. Then the same again with case ignored and a date stamp after either id dropped
func Overridden(model string, overrides map[string]any, order []string) (string, bool) {
	_, effort, ok := OverriddenBy(model, overrides, order)
	return effort, ok
}

// Entry of the per-model overrides that gives the model its effort, as Overridden finds it, with the effort. false when none does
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
	if key, effort, ok := matched(model, overrides, keys, func(s string) string { return s }); ok {
		return key, effort, true
	}
	return matched(model, overrides, keys, loosened)
}

// The first key that names the model with an effort that parses, and that effort, each id read through the form given first
func matched(model string, overrides map[string]any, keys []string, form func(string) string) (string, string, bool) {
	variants := spellings(form(model))
	for _, v := range variants {
		for _, key := range keys {
			if form(key) != v {
				continue
			}
			if effort, ok := ParseEffort(overrides[key]); ok {
				return key, effort, true
			}
		}
	}
	known := make(map[string]bool, len(variants))
	for _, v := range variants {
		known[v] = true
	}
	for _, key := range keys {
		written := form(key)
		if !strings.Contains(written, "/") {
			continue
		}
		parts := strings.Split(written, "/")
		forms := spellings(parts[len(parts)-1])
		if len(parts) >= 3 {
			forms = append(forms, spellings(strings.Join(parts[1:], "/"))...)
		}
		for _, f := range forms {
			if known[f] {
				if effort, ok := ParseEffort(overrides[key]); ok {
					return key, effort, true
				}
				break
			}
		}
	}
	return "", "", false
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
