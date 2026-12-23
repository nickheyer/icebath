package models

import (
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/models"
	routerconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/router/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Register registers Ramp Router's model listing.
func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: routerconfig.Name, Read: Read})
}

// Read parses reasoning capability and effort levels from router.capabilities.reasoning, filtering out unknown efforts.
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
		log.Debug().Str("model", facts.ID).Msg("ignoring Ramp Router reasoning entry without supported flag or efforts")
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
		log.Info().Str("model", facts.ID).Strs("efforts", unknown).Msg("ignoring unknown Ramp Router reasoning efforts")
	}
	facts.Reasoning.Known, facts.Reasoning.Takes = true, true
	if len(known) > 0 {
		facts.Reasoning.Efforts = known
	}
}
