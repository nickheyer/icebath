package server

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providertarget "github.com/nickheyer/icebath/v2/internal/provider/target"
)

// A short name for a model the profile's model shortcuts set: the model and the provider of the profile it runs on, by its id, empty for
// the provider in effect. The model as the user wrote it too, every ${NAME} kept, which is what is shown of it
type alias struct {
	name     string
	model    string
	provider string
	// The model as the user wrote it
	writtenModel string
	// The shortcut gives an address or a key of its own, which a session keeps only by the shortcut's name
	direct bool
}

// Text of a field of a shortcut, empty for one unset or empty
func aliasField(value any) string {
	if !config.Truthy(value) {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

// Shortcuts of the profile by lowercased name, in the order of their names, read as the one resolver reads them: one with no model left
// out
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

// Shortcut the model names, false for a model that names none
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

// Shortcut a model switch lands on: the one of the name, otherwise one whose model the name is, that of the provider in use first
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

// Instance and route of the model for a request about to go out, as routeModelBy gives them
func (a *Agent) routeModel(settings *config.Config, explicit, current, model string) (provider.Instance, provider.Route, error) {
	return a.routeModelBy(settings, explicit, current, model, routing(a.resolver().Request(a.ctx)))
}

// Instance and route of the model through the one resolver, the account read as the routing reads it: a model naming one of the profile's
// shortcuts runs where the shortcut says, with the address and key it gives, its model on the provider named explicitly when one is. Any
// other model on the provider named, otherwise the current one, otherwise the provider new sessions take
func (a *Agent) routeModelBy(settings *config.Config, explicit, current, model string, read routing) (provider.Instance, provider.Route, error) {
	resolver := a.resolver()
	t := resolver.Expand(settings, providertarget.Target{Provider: cmp.Or(explicit, current), Model: strings.TrimSpace(model)})
	if explicit != "" {
		// The address and key of a shortcut go with the provider it names, never to another named in its place
		if !strings.EqualFold(t.Provider, explicit) {
			t.BaseURL, t.APIKey, t.KeyEnv = "", "", ""
		}
		t.Provider = explicit
	}
	// A target with an address of its own and no provider runs on the profile's own server, which the resolver picks
	if t.Provider == "" && t.BaseURL == "" {
		first, _, _, err := a.firstProvider(settings)
		if err != nil {
			return provider.Instance{}, provider.Route{}, err
		}
		t.Provider = first
	}
	return resolver.At(settings, t, providertarget.Read(read))
}
