package credentials

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	lmstudioconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
)

func Register(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: lmstudioconfig.Name, Variables: []string{lmstudioconfig.APIKeyEnv}})
}
