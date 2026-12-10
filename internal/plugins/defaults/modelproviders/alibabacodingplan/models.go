package alibabacodingplan

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	alibabacodingplanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibabacodingplan/config"
)

// registerModels registers model discovery for each Coding Plan variant using its OpenAI-compatible models endpoint.
func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: alibabacodingplanconfig.IntlName})
	registry.Register(models.Listing{Provider: alibabacodingplanconfig.CNName})
}
