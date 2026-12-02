package credentials

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	deepseekconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepseek/config"
)

func Register(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: deepseekconfig.Name, Variables: []string{deepseekconfig.APIKeyEnv}})
}
