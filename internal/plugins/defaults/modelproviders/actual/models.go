package actual

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/models"
	actualconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/actual/config"
	actualprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/actual/provider"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// catalog lists models from an Actual Computer account or local compatible server.
type catalog struct{}

func registerModels(registry *models.Registry) {
	registry.Register(catalog{})
}

func (catalog) Kinds() []string { return []string{actualconfig.Name} }

// List fetches the models endpoint for the account's normalized base URL and returns parsed model facts.
func (catalog) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	items, ok := models.Fetch(ctx, env.Config, route, actualprovider.NormalizeBaseURL(route.BaseURL)+"/models")
	if !ok {
		return nil, false
	}
	return models.Rows(items, nil), true
}
