package credentials

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	xaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
)

func Register(registry *credentials.Registry) {
	registry.Register(oauth{})
	registry.Register(credentials.Keyed{Provider: xaiconfig.Name, Variables: []string{xaiconfig.APIKeyEnv}})
}
