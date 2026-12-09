package models

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Owner is a provider of the profile whose kept listing has a model
type Owner struct {
	Provider string // the provider's id in the profile
	Label    string
	Model    string // the id as that provider lists it
}

// Owners returns the profile's providers other than the route's whose kept listing of the current identity lists the model: exactly,
// then without regard to case, then, for a provider of an aggregator kind (Spec.Aggregator), by the part after its first slash.
// Providers of a vendor's own kind come before aggregators. Nothing is fetched
func (m *Models) Owners(cfg *config.Config, route provider.Route, model string) []Owner {
	model = strings.TrimSpace(model)
	if m == nil || m.providers == nil || model == "" {
		return nil
	}
	var own, aggregators []Owner
	for _, instance := range m.providers.Instances(cfg) {
		// Hidden is a provider whose models the model list offers none of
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

// listedAs returns the id of the chat row that is not hidden and names the model: exactly, then without regard to case, then, for an
// aggregator, by the part of the row's id after its first slash, exactly and then without regard to case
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
