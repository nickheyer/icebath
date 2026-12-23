package nebiustokenfactory

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	nebiustokenfactoryconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: nebiustokenfactoryconfig.Name, Variables: []string{nebiustokenfactoryconfig.APIKeyEnv, nebiustokenfactoryconfig.TokenFactoryAPIKeyEnv}})
}
