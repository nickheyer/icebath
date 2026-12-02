package models

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	minimaxconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/minimax/config"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listed{Provider: minimaxconfig.GlobalName})
	registry.Register(models.Listed{Provider: minimaxconfig.CNName})
	registry.Register(models.Listed{Provider: minimaxconfig.OAuthName})
}
