package gmi

import (
	"github.com/lotekrelay/icebath/v2/internal/models"
	gmiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/gmi/config"
)

// registerModels registers GMI Cloud's OpenAI-compatible model listing.
func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: gmiconfig.Name})
}
