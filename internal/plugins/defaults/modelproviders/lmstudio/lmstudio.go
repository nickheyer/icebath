// LM Studio: models a person runs on this computer in LM Studio, which icebath has it load before a session's requests go out
package lmstudio

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/tokenizers"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	l := loader.New()
	provider.Register(registries.Provider, l)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
	runner.Register(registries.Runner, l)
	doctor.Register(registries.Doctor, registries.Provider, registries.Credentials)
	status.Register(registries.Status, registries.Provider, registries.Credentials, l)
	monitoring.Register(registries.Monitoring, l)
}
