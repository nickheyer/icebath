package lmstudio

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	lmstudioconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: lmstudioconfig.Name, Variables: []string{lmstudioconfig.APIKeyEnv}})
}
