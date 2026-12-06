package xiaomi

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	xiaomiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xiaomi/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: xiaomiconfig.Name, Variables: []string{xiaomiconfig.APIKeyEnv}})
}
