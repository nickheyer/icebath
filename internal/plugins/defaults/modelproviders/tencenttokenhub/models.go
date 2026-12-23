package tencenttokenhub

import (
	"github.com/lotekrelay/icebath/v2/internal/models"
	tencenttokenhubconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/tencenttokenhub/config"
)

func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: tencenttokenhubconfig.TokenHubName})
	registry.Register(models.Listing{Provider: tencenttokenhubconfig.TokenPlanName})
}
