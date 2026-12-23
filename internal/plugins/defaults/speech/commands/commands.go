package commands

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/commands/service"
)

func Register(registries *plugins.Registries) {
	service.Register(registries.Speech)
}
