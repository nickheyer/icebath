package models

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Prefixed reports whether the route's cached listing contains model only with a unique <vendor>/ prefix.
func (m *Models) Prefixed(ctx context.Context, cfg *config.Config, route provider.Route, model string) bool {
	model = strings.TrimSpace(model)
	if model == "" || strings.Contains(model, "/") {
		return false
	}
	rows, ok := m.Listing(Offline(ctx), cfg, route, false)
	if !ok {
		return false
	}
	found := ""
	for _, row := range rows {
		id := strings.TrimSpace(row.ID)
		if strings.EqualFold(id, model) {
			return false
		}
		vendor, bare, cut := strings.Cut(id, "/")
		if !cut || strings.TrimSpace(vendor) == "" || !strings.EqualFold(strings.TrimSpace(bare), model) {
			continue
		}
		if found != "" && found != id {
			return false
		}
		found = id
	}
	return found != ""
}
