package aigateway

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	aigatewayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/aigateway/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: aigatewayconfig.Name, Variables: []string{aigatewayconfig.APIKeyEnv}})
}
