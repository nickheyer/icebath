package alibaba

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	alibabaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: alibabaconfig.IntlName, Variables: []string{alibabaconfig.DashScopeAPIKeyEnv}})
	registry.Register(credentials.Keyed{Provider: alibabaconfig.CNName, Variables: []string{alibabaconfig.DashScopeAPIKeyEnv}})
	registry.Register(credentials.Keyed{Provider: alibabaconfig.TokenPlanName, Variables: []string{alibabaconfig.TokenPlanAPIKeyEnv}})
	registry.Register(credentials.Keyed{Provider: alibabaconfig.TokenPlanCNName, Variables: []string{alibabaconfig.TokenPlanCNAPIKeyEnv, alibabaconfig.TokenPlanAPIKeyEnv}})
}
