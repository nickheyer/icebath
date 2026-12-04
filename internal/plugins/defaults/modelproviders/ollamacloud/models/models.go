package models

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	ollamacloudconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/ollamacloud/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type catalog struct{}

func Register(registry *models.Registry) {
	registry.Register(catalog{})
}

func (catalog) Models(ctx context.Context, cfg *config.Config, route provider.Route) ([]string, bool) {
	if route.Spec != ollamacloudconfig.Name {
		return nil, false
	}
	return models.List(ctx, cfg, route, "")
}

// Models Ollama Cloud lists, then those models.dev knows it serves by their names without the cloud suffix. The latter alone stand in when
// it lists none
func (c catalog) Catalog(ctx context.Context, env *models.Env) (models.Catalog, bool) {
	if env.Route.Spec != ollamacloudconfig.Name {
		return models.Catalog{}, false
	}
	var listed []string
	if env.Route.APIKey != "" {
		listed, _ = c.Models(ctx, env.Config, env.Route)
	}
	var known []string
	for _, id := range env.Host.Agentic(env.Config, env.Route, true) {
		known = append(known, strings.TrimSuffix(strings.TrimSuffix(id, ":cloud"), "-cloud"))
	}
	return models.Catalog{IDs: models.Merge(listed, known), Fallback: len(listed) == 0}, true
}
