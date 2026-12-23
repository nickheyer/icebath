package openwakeword

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/openwakeword/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/openwakeword/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/openwakeword/service"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config, service.Bundled(registries.Packages.Host()))
	packages.Register(registries.Packages)
	service.Register(registries.Speech)
}
