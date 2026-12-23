package fal

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/fal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/fal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/fal/generate"
)

func Register(registries *plugins.Registries) {
	services := generate.Register(registries.Generation)
	config.Register(registries.Config, services.Upscalers)
	doctor.Register(registries.Doctor)
}
