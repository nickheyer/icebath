package fasterwhisper

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/fasterwhisper/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/fasterwhisper/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/fasterwhisper/service"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	service.Register(registries.Speech)
}
