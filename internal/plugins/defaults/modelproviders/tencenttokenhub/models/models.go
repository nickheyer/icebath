package models

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	tencenttokenhubconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/tencenttokenhub/config"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: tencenttokenhubconfig.TokenHubName})
	registry.Register(models.Listing{Provider: tencenttokenhubconfig.TokenPlanName})
}
