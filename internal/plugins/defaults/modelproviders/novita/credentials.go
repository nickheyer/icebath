package novita

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	novitaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/novita/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: novitaconfig.Name, Variables: []string{novitaconfig.APIKeyEnv}})
}
