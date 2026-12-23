package mistral

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/mistral/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/mistral/service"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	service.Register(registries.Speech)
}
