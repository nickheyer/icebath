package firecrawl

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/firecrawl/browser"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/firecrawl/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/firecrawl/web"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	web.Register(registries.Web)
}

func RegisterBrowser(registries *plugins.Registries) {
	config.RegisterBrowser(registries.Config)
	browser.Register(registries.Browser)
}
