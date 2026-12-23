package upstage

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	upstageconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/upstage/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: upstageconfig.Name, Variables: []string{upstageconfig.APIKeyEnv}})
}
