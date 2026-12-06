package gmi

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	gmiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gmi/config"
)

// Register registers GMI Cloud's OpenAI-style models listing, read with every field the generic reader knows.
func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: gmiconfig.Name})
}
