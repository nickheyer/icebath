package azurefoundry

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	packages.Register(registries.Packages)
	credentials.Register(registries.Credentials, registries.Config, registries.Packages)
	models.Register(registries.Models)
	app.Register(registries.Connectors)
	cli.Register(registries.SignIns)
	tokenizers.Register(registries.Tokenizers)
}
