// Package llamacpp manages local model execution using llama.cpp, including runtime installation, server supervision, Hugging Face downloads, and local server discovery.
package llamacpp

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/provider"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/status"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/tokenizers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/uninstall"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	e := engine.New(registries.Config, registries.Packages.Host(), registries.Terminal.Host(), registries.Provider,
		registries.Tokenizers.Host())
	provider.Register(registries.Provider, e)
	tokenizers.Register(registries.Tokenizers, e)
	registerCredentials(registries.Credentials, e)
	models.Register(registries.Models, e)
	registerRunner(registries.Runner, registries.Config, e)
	// LocalModelsService and /llamacpp run one verb layer, so a verb does and says the same through either.
	verbs := server.NewVerbs(e)
	server.Register(registries.Server, registries.Config, e, verbs)
	slash.Register(registries.Slash, e, verbs)
	doctor.Register(registries.Doctor, e)
	status.Register(registries.Status, e)
	security.Register(registries.Security, e)
	registerBackup(registries.Backup, e)
	uninstall.Register(registries.Uninstall, e)
}
