package sherpa

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/sherpa/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/sherpa/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/sherpa/service"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config, models.Names(registries.Speech.Host()))
	service.Register(registries.Speech)
}
