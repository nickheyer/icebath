package models

import (
	"encoding/json"
	"math"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

const (
	imageCostCache = "image_token_costs.json"
	// The tokens one image may plausibly cost: an observation outside them is noise of the text estimate, not an image's price
	leastImageCost = 64
	mostImageCost  = 32_768
	// imageCostWeight is the share a new observation takes of the learned price
	imageCostWeight = 0.5
)

// ImageCost returns the tokens one image costs on the route's model and host, as the provider's own usage taught, and true; 0 and false
// when nothing was learned, and the caller then prices an image at its default.
func (m *Models) ImageCost(cfg *config.Config, route provider.Route) (int, bool) {
	key, ok := imageKey(route)
	if !ok {
		return 0, false
	}
	cost, ok := imageCosts(readJSON(m.of(cfg).file(imageCostCache)))[key]
	return cost, ok
}

// LearnImageCost records one image's cost that the provider's usage showed on the route's model and host, half way from the price learned
// before toward it, and returns the price learned. ok is false for a cost outside the plausible band, which teaches nothing. The prices
// are kept in the profile's cache, so a new session starts with them.
func (m *Models) LearnImageCost(cfg *config.Config, route provider.Route, observed int) (int, bool) {
	key, ok := imageKey(route)
	if !ok || observed < leastImageCost || observed > mostImageCost {
		return 0, false
	}
	learned := observed
	err := fsx.Update(m.of(cfg).file(imageCostCache), 0o600, func(old []byte) ([]byte, error) {
		costs := imageCosts(decodeJSON(old))
		if prior, held := costs[key]; held {
			learned = int(float64(prior) + imageCostWeight*float64(observed-prior))
		}
		costs[key] = learned
		return json.Marshal(costs)
	})
	if err != nil {
		log.Debug().Err(err).Str("model", route.Model).Msg("A learned image token cost could not be saved")
	}
	return learned, true
}

// imageKey returns the key an image's price is kept under: the model, an at sign and the host of the route's address
func imageKey(route provider.Route) (string, bool) {
	if strings.TrimSpace(route.Model) == "" {
		return "", false
	}
	return route.Model + "@" + httpx.BaseHost(route.BaseURL), true
}

// imageCosts returns the prices of the cache file's entries that are whole numbers inside the plausible band
func imageCosts(data map[string]any) map[string]int {
	costs := make(map[string]int, len(data))
	for key, raw := range data {
		if n, ok := raw.(float64); ok && n == math.Trunc(n) && n >= leastImageCost && n <= mostImageCost {
			costs[key] = int(n)
		}
	}
	return costs
}
