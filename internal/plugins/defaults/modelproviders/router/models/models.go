package models

import (
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	routerconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/router/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Register registers Ramp Router's model listing.
func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: routerconfig.Name, Read: Read})
}

// Read adds the reasoning facts Ramp Router's listing states under router.capabilities.reasoning: whether the model reasons and the efforts
// it takes. An effort off icebath's ladder is logged and left out, and a value of an unexpected shape is logged and gives no fact.
func Read(item map[string]any, facts *provider.Facts) {
	router, ok := item["router"].(map[string]any)
	if !ok {
		return
	}
	capabilities, _ := router["capabilities"].(map[string]any)
	reasoning, ok := capabilities["reasoning"].(map[string]any)
	if !ok {
		return
	}
	supported, stated := reasoning["supported"].(bool)
	if stated && !supported {
		facts.Reasoning = provider.Reasoning{Known: true}
		return
	}
	levels, listed := reasoning["efforts"].([]any)
	if !stated && !listed {
		log.Debug().Str("model", facts.ID).Msg("A Ramp Router listing row has reasoning without a supported flag or efforts, so it was left out")
		return
	}
	var known, unknown []string
	for _, raw := range levels {
		level, _ := raw.(map[string]any)
		value, _ := level["value"].(string)
		switch value = strings.ToLower(strings.TrimSpace(value)); {
		case value == "":
		case provider.Rung(value) >= 0:
			known = append(known, value)
		default:
			unknown = append(unknown, value)
		}
	}
	if len(unknown) > 0 {
		log.Info().Str("model", facts.ID).Strs("efforts", unknown).Msg("A Ramp Router model lists reasoning efforts icebath doesn't know, so they were left out")
	}
	facts.Reasoning.Known, facts.Reasoning.Takes = true, true
	if len(known) > 0 {
		facts.Reasoning.Efforts = known
	}
}
