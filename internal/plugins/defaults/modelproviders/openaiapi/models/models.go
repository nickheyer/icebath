package models

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	openaiapiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaiapi/config"
)

// Register registers the listing of OpenAI's API. Its models reply states each model's id, maker and creation time; every other fact comes
// from the models.dev registry through the host.
func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: openaiapiconfig.Name})
}
