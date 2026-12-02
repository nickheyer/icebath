package models

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	lmstudioconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// LM Studio's list of models, read live each time it is asked for, its listing kept for the reasoning options of the models it lists
type catalog struct {
	listings *listings
}

func Register(registry *models.Registry) {
	shared := &listings{}
	registry.Register(catalog{listings: shared})
	registry.Register(&reasoning{held: map[string][]string{}, listings: shared})
}

func (c catalog) Models(ctx context.Context, cfg *config.Config, route provider.Route) ([]string, bool) {
	if route.Spec != lmstudioconfig.Name {
		return nil, false
	}
	root := models.LMStudioRoot(route.BaseURL)
	if root == "" {
		return nil, false
	}
	headers := map[string]string{"User-Agent": provider.UserAgent("icebath-cli")}
	if token := strings.TrimSpace(route.APIKey); token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	data, err := models.GetJSON(ctx, cfg, root+"/api/v1/models", 5*time.Second, headers)
	if err != nil {
		return nil, false
	}
	c.listings.keep(route, data)
	document, _ := data.(map[string]any)
	entries, ok := document["models"].([]any)
	if !ok {
		return nil, false
	}
	keys := []string{}
	for _, raw := range entries {
		entry, ok := raw.(map[string]any)
		if kind, _ := entry["type"].(string); !ok || strings.ToLower(strings.TrimSpace(kind)) == "embedding" {
			continue
		}
		key, _ := entry["key"].(string)
		if key == "" {
			key, _ = entry["id"].(string)
		}
		if id := strings.TrimSpace(key); id != "" && !slices.Contains(keys, id) {
			keys = append(keys, id)
		}
	}
	return keys, true
}
