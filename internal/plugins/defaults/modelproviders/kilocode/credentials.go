package kilocode

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	kilocodeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/kilocode/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: kilocodeconfig.Name, Variables: []string{kilocodeconfig.APIKeyEnv}})
}
