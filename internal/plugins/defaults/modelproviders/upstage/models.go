package upstage

import (
	"github.com/lotekrelay/icebath/v2/internal/models"
	upstageconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/upstage/config"
)

func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: upstageconfig.Name})
}
