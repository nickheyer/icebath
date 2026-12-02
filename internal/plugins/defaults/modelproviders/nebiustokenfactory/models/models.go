package models

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	nebiustokenfactoryconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type catalog struct{}

func Register(registry *models.Registry) {
	registry.Register(catalog{})
}

func (catalog) Models(ctx context.Context, cfg *config.Config, route provider.Route) ([]string, bool) {
	if route.Spec != nebiustokenfactoryconfig.Name {
		return nil, false
	}
	return models.List(ctx, cfg, route, target(route.BaseURL))
}

func target(base string) string {
	custom := strings.TrimRight(strings.TrimSpace(base), "/")
	if custom == "" || custom == strings.TrimRight(nebiustokenfactoryconfig.Endpoint, "/") {
		return nebiustokenfactoryconfig.ModelsURL
	}
	return custom + "/models"
}
