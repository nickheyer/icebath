package openai

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	openaicredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/provider"
)

// Register registers the OpenAI provider, credentials with their sign-in flows, and model listings.
func Register(registries *plugins.Registries) {
	openaiconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	openaicredentials.Register(registries.Credentials)
	models.Register(registries.Models)
}
