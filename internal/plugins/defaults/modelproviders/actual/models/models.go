package models

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	actualconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/actual/config"
	actualprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/actual/provider"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type catalog struct{}

func Register(registry *models.Registry) {
	registry.Register(catalog{})
}

func (catalog) Models(ctx context.Context, cfg *config.Config, route provider.Route) ([]string, bool) {
	if route.Spec != actualconfig.Name {
		return nil, false
	}
	return models.List(ctx, cfg, route, actualprovider.NormalizeBaseURL(route.BaseURL)+"/models")
}
