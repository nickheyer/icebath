package stepfun

import (
	"github.com/lotekrelay/icebath/v2/internal/models"
	stepfunconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/stepfun/config"
)

func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: stepfunconfig.Name})
}
