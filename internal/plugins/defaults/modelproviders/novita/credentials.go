package novita

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	novitaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/novita/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: novitaconfig.Name, Variables: []string{novitaconfig.APIKeyEnv}})
}
