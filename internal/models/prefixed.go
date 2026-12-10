package models

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Prefixed reports whether the route's listing holds the bare model id only as <vendor>/<id>: no listed id is the model itself and
// exactly one listed id is a vendor, a slash and the model, in any case. It answers from the listing this computer keeps, at any age, and
// asks no server, so a model no listing names is never taken for a prefixed one.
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
