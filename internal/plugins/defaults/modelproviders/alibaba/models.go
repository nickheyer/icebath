package alibaba

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	alibabaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/config"
)

// registerModels registers model discovery for each DashScope variant using its OpenAI-compatible models endpoint.
func registerModels(registry *models.Registry) {
	for _, kind := range []string{alibabaconfig.IntlName, alibabaconfig.CNName, alibabaconfig.TokenPlanName, alibabaconfig.TokenPlanCNName} {
		registry.Register(models.Listing{Provider: kind})
	}
}
