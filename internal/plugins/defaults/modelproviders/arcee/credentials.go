package arcee

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	arceeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/arcee/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: arceeconfig.Name, Variables: []string{arceeconfig.APIKeyEnv}})
}
