package huggingface

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	huggingfaceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: huggingfaceconfig.Name, Variables: []string{huggingfaceconfig.APIKeyEnv}})
}
