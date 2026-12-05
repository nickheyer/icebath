package xsearch

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/xsearch/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/xsearch/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/xsearch/tools"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/xai/hosted"
)

func Register(registries *plugins.Registries) {
	chooser := hosted.Chooser{Providers: registries.Provider, Creds: registries.Credentials, Models: registries.Models, Tool: tools.Name,
		PreferKey: true}
	config.Register(registries.Config, chooser)
	tools.Register(registries.Tools, registries.Provider, registries.Credentials, chooser)
	app.Register(registries.Views)
}
