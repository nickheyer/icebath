package deepseek

import (
	"github.com/lotekrelay/icebath/v2/internal/models"
	deepseekconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/deepseek/config"
)

// registerModels registers DeepSeek's OpenAI-compatible model listing.
func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: deepseekconfig.Name})
}
