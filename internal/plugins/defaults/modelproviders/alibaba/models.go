package alibaba

import (
	"github.com/lotekrelay/icebath/v2/internal/models"
	alibabaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/config"
)

// registerModels registers model discovery for Alibaba Cloud using the active account's OpenAI-compatible models endpoint.
func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: alibabaconfig.Name})
}
