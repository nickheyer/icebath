package deepseek

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	deepseekconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepseek/config"
)

// Register lists DeepSeek's models from its OpenAI compatible models listing, every fact an item states read by the host.
func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: deepseekconfig.Name})
}
