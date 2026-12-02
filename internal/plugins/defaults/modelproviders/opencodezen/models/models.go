package models

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	opencodezenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/opencodezen/config"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listed{Provider: opencodezenconfig.ZenName})
	registry.Register(models.Listed{Provider: opencodezenconfig.GoName})
}
