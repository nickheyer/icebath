package opencodezen

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	opencodezenconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/opencodezen/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: opencodezenconfig.ZenName, Variables: []string{opencodezenconfig.ZenAPIKeyEnv}})
	registry.Register(credentials.Keyed{Provider: opencodezenconfig.GoName, Variables: []string{opencodezenconfig.GoAPIKeyEnv}})
}
