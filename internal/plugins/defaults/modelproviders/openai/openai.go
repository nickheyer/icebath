package openai

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/app"
	openaicredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/provider"
)

type signins struct{}

func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{openaicredentials.SignIn, openaicredentials.Borrowed}
}

// Register registers the unified OpenAI provider, credentials, model listings, CLI sign-ins, and TUI connectors.
func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	openaicredentials.Register(registries.Credentials)
	models.Register(registries.Models)
	app.Register(registries.Connectors)
	registries.SignIns.Register(signins{})
}
