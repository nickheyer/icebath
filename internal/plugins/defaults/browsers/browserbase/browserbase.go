package browserbase

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/browsers/browserbase/browser"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/browsers/browserbase/config"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	browser.Register(registries.Browser)
}
