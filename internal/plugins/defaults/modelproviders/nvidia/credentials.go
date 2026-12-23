package nvidia

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	nvidiaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/nvidia/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: nvidiaconfig.Name, Variables: []string{nvidiaconfig.APIKeyEnv}})
}
