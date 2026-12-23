package commandcode

import (
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	commandcodeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/commandcode/config"
)

func registerCredentials(registry *credentials.Registry) {
	registry.Register(credentials.Keyed{Provider: commandcodeconfig.ChatName, Variables: []string{commandcodeconfig.APIKeyEnv}})
	registry.Register(credentials.Keyed{Provider: commandcodeconfig.AnthropicName, Variables: []string{commandcodeconfig.APIKeyEnv}})
}
