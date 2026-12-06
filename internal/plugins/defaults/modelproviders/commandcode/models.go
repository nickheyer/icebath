package commandcode

import (
	"github.com/nickheyer/icebath/v2/internal/models"
	commandcodeconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/commandcode/config"
)

// Register lists CommandCode's models for both kinds from the public models listing at the provider's base URL, read without a key.
// The host reads every fact each item states.
func registerModels(registry *models.Registry) {
	registry.Register(models.Listing{Provider: commandcodeconfig.ChatName, Public: true})
	registry.Register(models.Listing{Provider: commandcodeconfig.AnthropicName, Public: true})
}
