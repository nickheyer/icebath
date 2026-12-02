package models

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	kilocodeconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kilocode/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Prices the Kilo gateway lists, kept by address and key: an hour, two minutes when it listed none, one read of each at a time
type prices struct {
	reads *models.Reads[map[string]provider.Price]
}

// How long prices read stand, and how long a read that gave none stands
const (
	pricesTTL   = time.Hour
	pricesRetry = 2 * time.Minute
)

func Register(registry *models.Registry) {
	registry.Register(models.Listed{Provider: kilocodeconfig.Name})
	registry.Register(prices{reads: &models.Reads[map[string]provider.Price]{}})
}

// Answered by the listing registered beside it
func (prices) Models(context.Context, *config.Config, provider.Route) ([]string, bool) {
	return nil, false
}

// Prices the Kilo gateway lists, nothing for the models it marks free; those it can't price are left out
func (p prices) Prices(ctx context.Context, env *models.Env) (map[string]provider.Price, bool) {
	route := env.Route
	if route.Spec != kilocodeconfig.Name {
		return nil, false
	}
	key := strings.TrimRight(route.BaseURL, "/") + "\x00" + models.Identity(route.APIKey)
	return p.reads.Get(ctx, key, env.Refresh, func(ctx context.Context) (map[string]provider.Price, time.Duration) {
		out := fetchPrices(ctx, env)
		if len(out) == 0 {
			return out, pricesRetry
		}
		return out, pricesTTL
	}), true
}

// Prices the Kilo gateway lists for the key of the route now, none when they can't be read
func fetchPrices(ctx context.Context, env *models.Env) map[string]provider.Price {
	route := env.Route
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	if key := strings.TrimSpace(route.APIKey); key != "" {
		headers["Authorization"] = "Bearer " + key
	}
	data, err := models.Request(ctx, env.Config, "GET", strings.TrimSuffix(strings.TrimRight(route.BaseURL, "/"), "/v1")+"/models", headers, nil,
		8*time.Second)
	out := map[string]provider.Price{}
	if err != nil {
		return out
	}
	items, _ := data["data"].([]any)
	for _, item := range items {
		row, _ := item.(map[string]any)
		id, _ := row["id"].(string)
		listed, ok := row["pricing"].(map[string]any)
		if id == "" || !ok {
			continue
		}
		r := models.Row{Pricing: map[string]string{"prompt": models.Scalar(listed["prompt"]), "completion": models.Scalar(listed["completion"]),
			"cache_read": models.Scalar(listed["input_cache_read"]), "cache_write": models.Scalar(listed["input_cache_write"])}}
		if free, _ := row["isFree"].(bool); free {
			r.Pricing = map[string]string{"prompt": "0", "completion": "0"}
		}
		if _, err := strconv.ParseFloat(r.Pricing["prompt"], 64); err != nil {
			continue
		}
		if _, err := strconv.ParseFloat(r.Pricing["completion"], 64); err != nil {
			continue
		}
		if price, ok := r.Price(); ok {
			out[id] = price
		}
	}
	return out
}
