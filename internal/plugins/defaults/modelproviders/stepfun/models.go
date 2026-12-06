package stepfun

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	stepfunconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/stepfun/config"
)

func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: stepfunconfig.Name})
}
