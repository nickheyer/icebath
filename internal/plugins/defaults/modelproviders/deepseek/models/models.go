package models

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	deepseekconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepseek/config"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listed{Provider: deepseekconfig.Name})
}
