package kimicoding

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	kimicodingconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/kimicoding/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: kimicodingconfig.GlobalName, Variables: []string{kimicodingconfig.GlobalAPIKeyEnv, kimicodingconfig.GlobalCodingAPIKeyEnv}})
	registry.Register(credentials.Keyed{Provider: kimicodingconfig.CNName, Variables: []string{kimicodingconfig.CNAPIKeyEnv}})
}
