package sherpa

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/sherpa/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/sherpa/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/sherpa/service"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config, models.Names)
	service.Register(registries.Speech)
}
