package models

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	arceeconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/arcee/config"
)

// Register lists Arcee's models from its OpenAI compatible models listing, every fact an item states read by the host.
func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: arceeconfig.Name})
}
