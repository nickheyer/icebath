package xiaomi

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	xiaomiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xiaomi/config"
)

func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: xiaomiconfig.Name})
}
