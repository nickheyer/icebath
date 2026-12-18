package openai

import (
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	openaicredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/provider"
)

type signins struct{}

func (signins) SignIns() []credentials.SignIn {
	return []credentials.SignIn{openaicredentials.SignIn(), openaicredentials.Borrowed}
}

// Register registers the OpenAI provider, credentials, model listings, and CLI sign-ins.
func Register(registries *plugins.Registries) {
	openaiconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	openaicredentials.Register(registries.Credentials)
	models.Register(registries.Models)
	registries.SignIns.Register(signins{})
}
