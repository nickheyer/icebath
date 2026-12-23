package router

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	routerconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/router/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: routerconfig.Name, Variables: []string{routerconfig.APIKeyEnv, routerconfig.RouterAPIKeyEnv}})
}
