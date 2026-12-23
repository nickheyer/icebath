package zai

import (
	"github.com/lotekrelay/icebath/v2/internal/models"
	zaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/zai/config"
)

func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: zaiconfig.Name})
}
