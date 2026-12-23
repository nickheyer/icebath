package browseruse

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/browsers/browseruse/browser"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/browsers/browseruse/config"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	browser.Register(registries.Browser)
}
