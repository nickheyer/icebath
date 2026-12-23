package deepinfra

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	deepinfraconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/deepinfra/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: deepinfraconfig.Name, Variables: []string{deepinfraconfig.APIKeyEnv}})
}
