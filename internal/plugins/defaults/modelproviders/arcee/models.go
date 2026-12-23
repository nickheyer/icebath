package arcee

import (
	"github.com/lotekrelay/icebath/v2/internal/models"
	arceeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/arcee/config"
)

// registerModels registers model discovery for Arcee using its OpenAI-compatible models endpoint.
func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: arceeconfig.Name})
}
