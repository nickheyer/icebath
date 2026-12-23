package neutts

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/neutts/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/neutts/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/neutts/service"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	service.Register(registries.Speech)
}
