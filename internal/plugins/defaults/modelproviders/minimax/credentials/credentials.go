package credentials

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	minimaxconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/minimax/config"
)

func Register(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: minimaxconfig.GlobalName, Variables: []string{minimaxconfig.GlobalAPIKeyEnv}})
	registry.Register(credentials.Keyed{Provider: minimaxconfig.CNName, Variables: []string{minimaxconfig.CNAPIKeyEnv}})
	registry.Register(oauth{})
}
