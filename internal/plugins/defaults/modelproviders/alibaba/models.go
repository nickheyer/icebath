package alibaba

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	alibabaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/config"
)

// Register lists each DashScope kind's models from the kind's OpenAI compatible models listing. The host reads every fact an item states.
func registerModels(registry *models.Registry) {
	for _, kind := range []string{alibabaconfig.IntlName, alibabaconfig.CNName, alibabaconfig.TokenPlanName, alibabaconfig.TokenPlanCNName} {
		registry.Register(models.Listing{Provider: kind})
	}
}
