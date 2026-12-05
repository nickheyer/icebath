package models

import (
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	opencodezenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/opencodezen/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Register registers the OpenCode Zen and OpenCode Go model listings.
func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: opencodezenconfig.ZenName, Read: Read})
	registry.Register(models.Listing{Provider: opencodezenconfig.GoName, Read: Read})
}

// Read adds the APIs an OpenCode listing item states the model is served over: its supported_endpoints paths, then its provider object's
// AI SDK package. A value with an unexpected shape is logged and gives no API.
func Read(item map[string]any, facts *provider.Facts) {
	add := func(api provider.APIMode) {
		if api != "" && !slices.Contains(facts.APIs, api) {
			facts.APIs = append(facts.APIs, api)
		}
	}
	switch endpoints := item["supported_endpoints"].(type) {
	case []any:
		for _, raw := range endpoints {
			path, _ := raw.(string)
			add(provider.APIOfEndpoint(path))
		}
	case nil:
	default:
		log.Debug().Str("model", facts.ID).Msg("An OpenCode listing row has endpoints that are not a list, so they were left out")
	}
	switch served := item["provider"].(type) {
	case map[string]any:
		if pkg, ok := served["npm"].(string); ok {
			if api := provider.APIOfPackage(pkg); api != "" {
				add(api)
			} else {
				log.Debug().Str("model", facts.ID).Str("package", pkg).Msg("An OpenCode listing row gives an unknown SDK package, so its API was left out")
			}
		}
	case nil, string:
	default:
		log.Debug().Str("model", facts.ID).Msg("An OpenCode listing row has a provider that is not an object, so it was left out")
	}
}
