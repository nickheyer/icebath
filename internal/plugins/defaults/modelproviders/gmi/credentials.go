package gmi

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	gmiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/gmi/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: gmiconfig.Name, Variables: []string{gmiconfig.APIKeyEnv}})
}
