package porcupine

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/porcupine/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/porcupine/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/porcupine/service"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config, service.Keywords(registries.Packages.Host()))
	packages.Register(registries.Packages)
	service.Register(registries.Speech)
}
