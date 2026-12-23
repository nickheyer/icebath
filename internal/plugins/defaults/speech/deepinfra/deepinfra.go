package deepinfra

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/deepinfra/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/deepinfra/service"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	service.Register(registries.Speech)
}
