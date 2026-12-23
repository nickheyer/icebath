package tencenttokenhub

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	tencenttokenhubconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/tencenttokenhub/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: tencenttokenhubconfig.TokenHubName, Variables: []string{tencenttokenhubconfig.TokenHubAPIKeyEnv}})
	registry.Register(credentials.Keyed{Provider: tencenttokenhubconfig.TokenPlanName, Variables: []string{tencenttokenhubconfig.TokenPlanAPIKeyEnv}})
}
