// Local models: models this computer runs with llama.cpp's server, which icebath installs for its graphics, starts for a session that asks
// for a local model, supervises and shares between every icebath of the settings folder; the models it downloads from the catalog and
// Hugging Face, and other servers of models a person runs on this computer
package llamacpp

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/programs"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/tokenizers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/uninstall"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	e := engine.New(registries.Config, registries.Packages.Host(), registries.Terminal.Host(), registries.Provider,
		registries.Tokenizers.Host())
	provider.Register(registries.Provider, e)
	tokenizers.Register(registries.Tokenizers, e)
	credentials.Register(registries.Credentials, e)
	models.Register(registries.Models, e)
	runner.Register(registries.Runner, registries.Config, e)
	server.Register(registries.Server, registries.Config, e)
	slash.Register(registries.Slash, e)
	app.Register(registries.App)
	programs.Register(registries.Programs)
	doctor.Register(registries.Doctor, e)
	status.Register(registries.Status, e)
	security.Register(registries.Security, e)
	backup.Register(registries.Backup, e)
	uninstall.Register(registries.Uninstall, e)
}
