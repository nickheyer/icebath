package models

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	gmiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gmi/config"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listed{Provider: gmiconfig.Name})
}
