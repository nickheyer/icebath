package models

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// Picked describes a model selection found in profile configuration.
type Picked struct {
	// Where is the human-readable setting and section label.
	Where string
	// Key is the config key, suffixed with the table entry name when applicable.
	Key string
	// Route is the resolved route for the selected model and provider.
	Route provider.Route
	// Field is the entry field holding the model when Key names a table entry, or empty.
	Field string
}

// Picked returns all model selections configured in profile settings, excluding Approved models.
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
					for _, picked := range m.picks(cfg, where+", "+name, setting.Key+"."+name, fields[field.Key], named) {
						picked.Field = field.Key
						out = append(out, picked)
					}
				}
			}
		}
	}
	return out
}

// picks extracts Picked entries from a single model string or a list of provider:model strings.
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

// landing builds a Route for a model on the named provider.
func (m *Models) landing(cfg *config.Config, named, model string) provider.Route {
	route := provider.Route{Provider: named, Model: model}
	if instance, ok := m.providers.Instance(cfg, named); ok && named != "" {
		route.Provider, route.Spec, route.BaseURL, route.Mode = instance.ID, instance.Spec.Name, instance.Spec.BaseURL, instance.Spec.Mode
	}
	return route
}

// Move changes the model picked holds to the model named to on the same provider, keeping a list's other entries and provider prefixes.
func (m *Models) Move(cfg *config.Config, picked Picked, to string) error {
	key := picked.Key
	if picked.Field != "" {
		key += "." + picked.Field
	}
	var value any = to
	switch held := cfg.Get(key).(type) {
	case []any, []string:
		items := cast.ToStringSlice(held)
		for i, item := range items {
			own, model := providerconfig.Split(item, func(id string) bool { _, ok := m.providers.Instance(cfg, id); return ok })
			if strings.EqualFold(model, picked.Route.Model) && (own == "" || own == picked.Route.Provider) {
				items[i] = providerconfig.Pair(own, to)
			}
		}
		value = items
	}
	if err := cfg.Set(key, value); err != nil {
		return fmt.Errorf("Failed to change %s to %s: %w", picked.Where, to, err)
	}
	return nil
}
