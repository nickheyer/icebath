package credentials

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	metaaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/metaai/config"
)

func Register(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: metaaiconfig.Name, Variables: []string{metaaiconfig.APIKeyEnv, metaaiconfig.MetaAPIKeyEnv, metaaiconfig.MetaModelAPIKeyEnv}})
}
