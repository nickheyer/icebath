package provider

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	promptconfig "github.com/lotekrelay/icebath/v2/internal/prompt/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// PromptParts returns the parts of icebath's system prompt route's provider receives
func PromptParts(cfg *config.Config, route Route) []string {
	if parts, chosen := providerconfig.PromptChoice(cfg, route.Provider); chosen {
		return parts
	}
	parts := promptconfig.Parts()
	if route.Resolved == nil {
		return parts
	}
	return slices.DeleteFunc(parts, func(part string) bool { return slices.Contains(route.Resolved.PromptRefused, part) })
}
