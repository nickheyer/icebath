package models

import (
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	aigatewayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/aigateway/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: aigatewayconfig.Name, Public: true, Read: read})
}

// read takes the facts that only the AI Gateway's listing states for a model: the abilities in its tags, and its release time. The host
// reads the rest of the item: the id, name, owner, type, window, output limit and token prices. A tags field
// that is not a list of words is logged and read as stating nothing.
func read(item map[string]any, facts *provider.Facts) {
	if raw, stated := item["tags"]; stated && raw != nil {
		list, ok := raw.([]any)
		if !ok {
			log.Debug().Str("model", facts.ID).Msg("The AI Gateway listed a model's tags in an unknown shape, so they were not read")
		} else {
			tags := make([]string, 0, len(list))
			for _, tag := range list {
				if word, ok := tag.(string); ok {
					tags = append(tags, strings.ToLower(strings.TrimSpace(word)))
				}
			}
			tagged(tags, facts)
		}
	}
	if released, ok := item["released"].(float64); ok && released > 0 && facts.Released.IsZero() {
		facts.Released = time.Unix(int64(released), 0).UTC()
	}
}

// tagged sets the abilities that the gateway's tags state. The gateway tags every ability a model has, so a missing tag states that the
// model lacks it.
func tagged(tags []string, facts *provider.Facts) {
	facts.Tools = provider.TriOf(slices.Contains(tags, "tool-use"))
	facts.Reasoning.Known, facts.Reasoning.Takes = true, slices.Contains(tags, "reasoning")
	if slices.Contains(tags, "implicit-caching") {
		facts.Caching = provider.Yes
	}
	inputs := []string{"text"}
	if slices.Contains(tags, "vision") {
		inputs = append(inputs, "image")
	}
	if slices.Contains(tags, "file-input") {
		inputs = append(inputs, "pdf")
	}
	for _, input := range inputs {
		if !slices.Contains(facts.Inputs, input) {
			facts.Inputs = append(facts.Inputs, input)
		}
	}
}
