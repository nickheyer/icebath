package metaai

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	metaaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/metaai/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: metaaiconfig.Name, Variables: []string{metaaiconfig.APIKeyEnv, metaaiconfig.MetaAPIKeyEnv, metaaiconfig.MetaModelAPIKeyEnv}})
}
