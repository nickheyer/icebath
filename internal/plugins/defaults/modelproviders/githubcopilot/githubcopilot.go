package githubcopilot

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials, registries.Config)
	models.Register(registries.Models)
	app.Register(registries.Connectors)
	cli.Register(registries.SignIns)
	tokenizers.Register(registries.Tokenizers)
}
