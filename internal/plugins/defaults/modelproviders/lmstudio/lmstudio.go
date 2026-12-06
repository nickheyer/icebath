// LM Studio: models a user runs on this computer in LM Studio, which icebath has it load before a session's requests go out
package lmstudio

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/status"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	l := loader.New()
	provider.Register(registries.Provider, l)
	registerCredentials(registries.Credentials)
	models.Register(registries.Models)
	registerRunner(registries.Runner, l)
	doctor.Register(registries.Doctor, registries.Provider, registries.Credentials)
	status.Register(registries.Status, registries.Provider, registries.Credentials, l)
	registerMonitoring(registries.Monitoring, l)
}
