package gemini

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	geminiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gemini/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: geminiconfig.Name, Variables: []string{geminiconfig.GoogleAPIKeyEnv, geminiconfig.GeminiAPIKeyEnv}})
}
