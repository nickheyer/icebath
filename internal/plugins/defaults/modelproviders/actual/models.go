package actual

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/models"
	actualconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/actual/config"
	actualprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/actual/provider"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// catalog lists the models on an Actual account, or on a server on this machine that speaks Actual's API.
type catalog struct{}

func registerModels(registry *models.Registry) {
	registry.Register(catalog{})
}

// List reads the models listing at the account's base URL and returns every fact each listed item states. A base URL that names Actual's
// host or a server on this machine without a path gets /v1 added.
func (catalog) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Spec != actualconfig.Name {
		return nil, false
	}
	items, ok := models.Fetch(ctx, env.Config, route, actualprovider.NormalizeBaseURL(route.BaseURL)+"/models")
	if !ok {
		return nil, false
	}
	return models.Rows(items, nil), true
}
