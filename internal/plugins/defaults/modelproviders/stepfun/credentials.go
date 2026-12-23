package stepfun

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	stepfunconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/stepfun/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: stepfunconfig.Name, Variables: []string{stepfunconfig.APIKeyEnv}})
}
