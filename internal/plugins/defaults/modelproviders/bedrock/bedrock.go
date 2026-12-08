package bedrock

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/status"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	source := credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	app.Register(registries.Connectors)
	registerCli(registries.SignIns)
	doctor.Register(registries.Doctor, registries.Provider, source)
	status.Register(registries.Status, registries.Provider, source)
	security.Register(registries.Security, registries.Provider, source)
}
