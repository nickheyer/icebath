package server

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providertarget "github.com/lotekrelay/icebath/v2/internal/provider/target"
)

// alias represents a profile model shortcut, retaining both the expanded target and the unexpanded writtenModel.
type alias struct {
	name     string
	model    string
	provider string
	// Unexpanded model string written in config.
	writtenModel string
	// True when the shortcut specifies its own base URL or API key.
	direct bool
}

// aliasField extracts a trimmed string value from a config field, or empty if unset or falsy.
func aliasField(value any) string {
	if !config.Truthy(value) {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

// aliases returns configured model shortcuts sorted by lowercase name, omitting any without a model.
func aliases(settings *config.Config) []alias {
	written, _ := settings.Written(agentconfig.Aliases).(map[string]any)
	writtenBy := map[string]string{}
	for name, value := range written {
		if fields, ok := value.(map[string]any); ok {
			writtenBy[strings.ToLower(strings.TrimSpace(name))] = aliasField(fields[providertarget.ShortcutModel])
		}
	}
	shortcuts := providertarget.ReadShortcuts(settings, agentconfig.Aliases)
	out := make([]alias, 0, len(shortcuts))
	for _, name := range slices.Sorted(maps.Keys(shortcuts)) {
		t := shortcuts[name]
		out = append(out, alias{name: name, model: t.Model, provider: t.Provider, writtenModel: writtenBy[name],
			direct: t.BaseURL != "" || t.APIKey != "" || t.KeyEnv != ""})
	}
	return out
}

// lookupAlias returns the shortcut matching model by name, or false if not found.
func lookupAlias(settings *config.Config, model string) (alias, bool) {
	key := strings.ToLower(strings.TrimSpace(model))
	if key == "" {
		return alias{}, false
	}
	for _, a := range aliases(settings) {
		if a.name == key {
			return a, true
		}
	}
	return alias{}, false
}

// switchAlias resolves a shortcut by name or by matching model name, preferring the current provider.
func (a *Agent) switchAlias(settings *config.Config, current provider.Instance, model string) (alias, bool) {
	if found, ok := lookupAlias(settings, model); ok {
		return found, true
	}
	key := strings.ToLower(strings.TrimSpace(model))
	var fallback *alias
	for _, candidate := range aliases(settings) {
		if strings.ToLower(candidate.model) != key {
			continue
		}
		if current.ID != "" && cmp.Or(candidate.provider, current.ID) == current.ID {
			return candidate, true
		}
		if fallback == nil {
			fallback = &candidate
		}
	}
	if fallback != nil {
		return *fallback, true
	}
	return alias{}, false
}

// routeModel resolves the provider instance and route for model using the active request routing.
func (a *Agent) routeModel(settings *config.Config, explicit, current, model string) (provider.Instance, provider.Route, error) {
	return a.routeModelBy(settings, explicit, current, model, routing(a.resolver().Request(a.ctx)))
}

// routeModelBy resolves the provider instance and route for model, applying shortcut targets and falling back to current or first provider.
func (a *Agent) routeModelBy(settings *config.Config, explicit, current, model string, read routing) (provider.Instance, provider.Route, error) {
	resolver := a.resolver()
	t := resolver.Expand(settings, providertarget.Target{Provider: cmp.Or(explicit, current), Model: strings.TrimSpace(model)})
	if explicit != "" {
		// Discard shortcut endpoint and key overrides when explicit selects a different provider.
		if !strings.EqualFold(t.Provider, explicit) {
			t.BaseURL, t.APIKey, t.KeyEnv = "", "", ""
		}
		t.Provider = explicit
	}
	// Route targets with a custom base URL and no provider ID to the profile's default server.
	if t.Provider == "" && t.BaseURL == "" {
		first, _, _, err := a.firstProvider(settings)
		if err != nil {
			return provider.Instance{}, provider.Route{}, err
		}
		t.Provider = first
	}
	return resolver.At(settings, t, providertarget.Read(read))
}
