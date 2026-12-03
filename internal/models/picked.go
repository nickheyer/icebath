package models

import (
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// A model a setting of the profile picks, as the audit and the doctor weigh what the profile uses
type Picked struct {
	// Where it is set, as a person finds it: the setting and its section, with the entry of a table
	Where string
	// Key of the setting, with the name of the entry of a table after it
	Key string
	// Route of the model on the provider of the profile it names, the provider empty when the setting names none
	Route provider.Route
}

// Models the settings of the profile pick, each with the route it lands on: every setting that declares it picks a model, one by one in
// a list of them, and every field of the entries of a table that declares it does. Models not asked about names models, and uses none
func (m *Models) Picked(cfg *config.Config) []Picked {
	var out []Picked
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if setting.Key == modelsconfig.GuardAccepted {
				continue
			}
			where := setting.Title + " of " + section.Title
			if providerconfig.Kind(setting.Picks) == providerconfig.PickModel {
				named := providerconfig.Owner(setting.Key)
				if beside := providerconfig.Beside(setting.Key); beside != "" {
					named = cfg.GetString(beside)
				}
				out = append(out, m.picks(cfg, where, setting.Key, cfg.Get(setting.Key), named)...)
			}
			if setting.Entry == nil || setting.Kind() != config.Table {
				continue
			}
			table, _ := cfg.Get(setting.Key).(map[string]any)
			names := make([]string, 0, len(table))
			for name := range table {
				names = append(names, name)
			}
			slices.Sort(names)
			for _, name := range names {
				fields, _ := table[name].(map[string]any)
				for _, field := range setting.Entry.Fields {
					if field.Key == "" || providerconfig.Kind(field.Picks) != providerconfig.PickModel {
						continue
					}
					named := ""
					if beside := providerconfig.Beside(field.Key); beside != "" {
						named = cast.ToString(fields[beside])
					}
					out = append(out, m.picks(cfg, where+", "+name, setting.Key+"."+name, fields[field.Key], named)...)
				}
			}
		}
	}
	return out
}

// Models a value of a setting picks: one model, of the provider named, or a list of them each naming its own
func (m *Models) picks(cfg *config.Config, where, key string, value any, named string) []Picked {
	var out []Picked
	switch held := value.(type) {
	case string:
		if model := strings.TrimSpace(held); model != "" {
			out = append(out, Picked{Where: where, Key: key, Route: m.landing(cfg, named, model)})
		}
	case []any, []string:
		for _, item := range cast.ToStringSlice(held) {
			own, model := providerconfig.Split(item, func(id string) bool { _, ok := m.providers.Instance(cfg, id); return ok })
			if model != "" {
				out = append(out, Picked{Where: where, Key: key, Route: m.landing(cfg, own, model)})
			}
		}
	}
	return out
}

// Route a model lands on at the provider of the profile named: its kind and address, the name alone for a provider the profile lacks
func (m *Models) landing(cfg *config.Config, named, model string) provider.Route {
	route := provider.Route{Provider: named, Model: model}
	if instance, ok := m.providers.Instance(cfg, named); ok && named != "" {
		route.Provider, route.Spec, route.BaseURL, route.Mode = instance.ID, instance.Spec.Name, instance.Spec.BaseURL, instance.Spec.Mode
	}
	return route
}
