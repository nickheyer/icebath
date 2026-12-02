package credentials

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	openaiapiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaiapi/config"
)

func Register(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: openaiapiconfig.Name, Variables: []string{openaiapiconfig.APIKeyEnv}})
}
