package models

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	arceeconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/arcee/config"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listed{Provider: arceeconfig.Name})
}
