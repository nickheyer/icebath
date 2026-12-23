package deepseek

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	deepseekconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/deepseek/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: deepseekconfig.Name, Variables: []string{deepseekconfig.APIKeyEnv}})
}
