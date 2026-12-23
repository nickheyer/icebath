package whispercpp

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/whispercpp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/whispercpp/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/whispercpp/service"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	service.Register(registries.Speech, registries.Packages.Host())
}
