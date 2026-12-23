package azurefoundry

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/credentials"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	packages.Register(registries.Packages)
	source := credentials.Register(registries.Credentials, registries.Config, registries.Packages)
	models.Register(registries.Models)
	doctor.Register(registries.Doctor, registries.Provider, source)
}
