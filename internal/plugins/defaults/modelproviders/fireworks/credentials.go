package fireworks

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	fireworksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: fireworksconfig.Name, Variables: []string{fireworksconfig.APIKeyEnv}})
}
