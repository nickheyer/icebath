package models

import (
	"encoding/json"
	"math"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

const (
	imageCostCache = "image_token_costs.json"
	// Plausible token count bounds for a single image. Observations outside this range are ignored.
	leastImageCost = 64
	mostImageCost  = 32_768
	// imageCostWeight is the exponential moving average weight for new image cost observations.
	imageCostWeight = 0.5
)

// ImageCost returns the learned per-image token cost for the route's model and host, or false if none is recorded.
func (m *Models) ImageCost(cfg *config.Config, route provider.Route) (int, bool) {
	key, ok := imageKey(route)
	if !ok {
		return 0, false
	}
	cost, ok := imageCosts(readJSON(m.of(cfg).file(imageCostCache)))[key]
	return cost, ok
}

// LearnImageCost updates the learned per-image token cost for the route's model and host using an exponential moving average.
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
		log.Debug().Err(err).Str("model", route.Model).Msg("Failed to save learned image token cost")
	}
	return learned, true
}

// imageKey returns the cache key combining model ID and base host.
func imageKey(route provider.Route) (string, bool) {
	if strings.TrimSpace(route.Model) == "" {
		return "", false
	}
	return route.Model + "@" + httpx.BaseHost(route.BaseURL), true
}

// imageCosts extracts valid integer image costs within the plausible range.
func imageCosts(data map[string]any) map[string]int {
	costs := make(map[string]int, len(data))
	for key, raw := range data {
		if n, ok := raw.(float64); ok && n == math.Trunc(n) && n >= leastImageCost && n <= mostImageCost {
			costs[key] = int(n)
		}
	}
	return costs
}

// ImageTypes returns the image MIME types the server behind route decodes: the route kind's own list, or, for a route of another kind
// (such as a custom provider) whose address serves a detected local runtime, that runtime's list. It returns nil when neither states one,
// so the caller's default applies. A server that silently drops an image format it cannot decode then still receives only formats it reads.
func (m *Models) ImageTypes(cfg *config.Config, route provider.Route) []string {
	if spec := m.Spec(route); len(spec.ImageTypes) > 0 {
		return slices.Clone(spec.ImageTypes)
	}
	if instance, ok := m.providers.Instance(cfg, route.Provider); ok && len(instance.Spec.ImageTypes) > 0 {
		return slices.Clone(instance.Spec.ImageTypes)
	}
	if strings.TrimSpace(route.BaseURL) == "" {
		return nil
	}
	if kind := m.Kind(route.BaseURL); kind != "" && kind != route.Spec {
		if spec, ok := m.providers.Spec(kind); ok && len(spec.ImageTypes) > 0 {
			return slices.Clone(spec.ImageTypes)
		}
	}
	return nil
}
