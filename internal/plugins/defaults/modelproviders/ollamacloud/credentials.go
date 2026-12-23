package ollamacloud

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	ollamacloudconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/ollamacloud/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: ollamacloudconfig.Name, Variables: []string{ollamacloudconfig.APIKeyEnv}})
}
