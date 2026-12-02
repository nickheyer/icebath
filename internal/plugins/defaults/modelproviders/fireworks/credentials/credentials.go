package credentials

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	fireworksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/config"
)

func Register(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: fireworksconfig.Name, Variables: []string{fireworksconfig.APIKeyEnv}})
}
