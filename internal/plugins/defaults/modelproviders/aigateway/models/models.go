package models

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	aigatewayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/aigateway/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The AI Gateway's models, and the prices it lists for them kept by address: an hour, two minutes when it listed none, one read of an address
// at a time
type catalog struct {
	prices *models.Reads[map[string]provider.Price]
}

// How long prices read stand, and how long a read that gave none stands
const (
	pricesTTL   = time.Hour
	pricesRetry = 2 * time.Minute
)

func Register(registry *models.Registry) {
	registry.Register(catalog{prices: &models.Reads[map[string]provider.Price]{}})
	registry.Register(models.Listed{Provider: aigatewayconfig.Name})
}

func (catalog) Models(ctx context.Context, cfg *config.Config, route provider.Route) ([]string, bool) {
	key := strings.TrimSpace(route.APIKey)
	if route.Spec != aigatewayconfig.Name || key == "" {
		return nil, false
	}
	headers := map[string]string{"Authorization": "Bearer " + key, "User-Agent": provider.UserAgent("icebath-cli")}
	data, err := models.GetJSON(ctx, cfg, strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")+"/models", 5*time.Second, headers)
	if err != nil {
		return nil, false
	}
	document, ok := data.(map[string]any)
	if !ok {
		return nil, false
	}
	items, _ := document["data"].([]any)
	ids := []string{}
	for _, item := range items {
		row, _ := item.(map[string]any)
		id, _ := row["id"].(string)
		tags, _ := row["tags"].([]any)
		if id != "" && row["type"] == "language" && slices.Contains(tags, any("tool-use")) {
			ids = append(ids, id)
		}
	}
	return ids, len(ids) > 0
}

// Prices the AI Gateway lists for its models, its input and output a token
func (c catalog) Prices(ctx context.Context, env *models.Env) (map[string]provider.Price, bool) {
	if env.Route.Spec != aigatewayconfig.Name {
		return nil, false
	}
	base := strings.TrimRight(env.Route.BaseURL, "/")
	return c.prices.Get(ctx, base, env.Refresh, func(ctx context.Context) (map[string]provider.Price, time.Duration) {
		prices := fetchPrices(ctx, env, base)
		if len(prices) == 0 {
			return prices, pricesRetry
		}
		return prices, pricesTTL
	}), true
}

// Prices the AI Gateway at the address lists now, nil when it can't be read
func fetchPrices(ctx context.Context, env *models.Env, base string) map[string]provider.Price {
	data, err := models.Request(ctx, env.Config, "GET", base+"/models", map[string]string{"Accept": "application/json"}, nil, 8*time.Second)
	if err != nil {
		return nil
	}
	prices := map[string]provider.Price{}
	items, _ := data["data"].([]any)
	for _, item := range items {
		row, _ := item.(map[string]any)
		id, _ := row["id"].(string)
		listed, ok := row["pricing"].(map[string]any)
		if id == "" || !ok {
			continue
		}
		r := models.Row{Pricing: map[string]string{"prompt": models.Scalar(listed["input"]), "completion": models.Scalar(listed["output"]),
			"cache_read": models.Scalar(listed["input_cache_read"]), "cache_write": models.Scalar(listed["input_cache_write"])}}
		if price, ok := r.Price(); ok {
			prices[id] = price
		}
	}
	return prices
}
