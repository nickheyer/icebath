package models

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	novitaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/novita/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Prices NovitaAI lists, kept by address and key: an hour, two minutes when it listed none, one read of each at a time
type prices struct {
	reads *models.Reads[map[string]provider.Price]
}

// How long prices read stand, and how long a read that gave none stands
const (
	pricesTTL   = time.Hour
	pricesRetry = 2 * time.Minute
)

func Register(registry *models.Registry) {
	registry.Register(models.Listed{Provider: novitaconfig.Name})
	registry.Register(prices{reads: &models.Reads[map[string]provider.Price]{}})
}

// Answered by the listing registered beside it
func (prices) Models(context.Context, *config.Config, provider.Route) ([]string, bool) {
	return nil, false
}

// Prices NovitaAI lists for the key, given for a million tokens in units of a hundredth of a cent
func (p prices) Prices(ctx context.Context, env *models.Env) (map[string]provider.Price, bool) {
	route := env.Route
	if route.Spec != novitaconfig.Name || strings.TrimSpace(route.APIKey) == "" {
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

// Prices NovitaAI lists for the key of the route now, none when they can't be read
func fetchPrices(ctx context.Context, env *models.Env) map[string]provider.Price {
	route := env.Route
	data, err := models.Request(ctx, env.Config, "GET", strings.TrimRight(route.BaseURL, "/")+"/models", map[string]string{"Authorization": "Bearer " + route.APIKey,
		"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}, nil, 8*time.Second)
	out := map[string]provider.Price{}
	if err != nil {
		return out
	}
	items, _ := data["data"].([]any)
	for _, item := range items {
		row, _ := item.(map[string]any)
		id, _ := row["id"].(string)
		input, hasInput := row["input_token_price_per_m"].(float64)
		output, hasOutput := row["output_token_price_per_m"].(float64)
		if id == "" || !hasInput && !hasOutput {
			continue
		}
		out[id] = provider.Price{Input: strconv.FormatFloat(input/10_000, 'f', -1, 64), Output: strconv.FormatFloat(output/10_000, 'f', -1, 64)}
	}
	return out
}
