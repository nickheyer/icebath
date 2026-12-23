package models

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Owner identifies another configured provider with a cached listing containing a model.
type Owner struct {
	Provider string // provider ID in the profile
	Label    string
	Model    string // model ID as listed by that provider
}

// Owners returns other configured providers with cached listings containing model, with direct providers before aggregators.
func (m *Models) Owners(cfg *config.Config, route provider.Route, model string) []Owner {
	model = strings.TrimSpace(model)
	if m == nil || m.providers == nil || model == "" {
		return nil
	}
	var own, aggregators []Owner
	for _, instance := range m.providers.Instances(cfg) {
		// Skip hidden providers.
		if instance.ID == route.Provider || !instance.Known || instance.Hidden {
			continue
		}
		rows, ok := m.keptForInstance(cfg, instance)
		if !ok {
			continue
		}
		id, ok := listedAs(rows, model, instance.Spec.Aggregator)
		if !ok {
			continue
		}
		owner := Owner{Provider: instance.ID, Label: instance.Label(), Model: id}
		if instance.Spec.Aggregator {
			aggregators = append(aggregators, owner)
		} else {
			own = append(own, owner)
		}
	}
	return append(own, aggregators...)
}

// listedAs matches model against visible chat rows, checking exact, case-insensitive, and aggregator suffix matches.
func listedAs(rows []provider.Facts, model string, aggregator bool) (string, bool) {
	tests := []func(id string) bool{
		func(id string) bool { return id == model },
		func(id string) bool { return strings.EqualFold(id, model) },
	}
	if aggregator {
		after := func(id string) string {
			_, rest, _ := strings.Cut(id, "/")
			return rest
		}
		tests = append(tests, func(id string) bool { return after(id) == model })
		tests = append(tests, func(id string) bool { return strings.EqualFold(after(id), model) })
	}
	for _, test := range tests {
		for _, row := range rows {
			if row.Chat() && !row.Hidden && test(row.ID) {
				return row.ID, true
			}
		}
	}
	return "", false
}
