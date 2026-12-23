package huggingface

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	huggingfaceconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: huggingfaceconfig.Name, Variables: []string{huggingfaceconfig.APIKeyEnv}})
}
