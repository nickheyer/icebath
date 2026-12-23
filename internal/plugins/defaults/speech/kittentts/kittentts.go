package kittentts

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/kittentts/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/kittentts/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/kittentts/service"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	service.Register(registries.Speech)
}
