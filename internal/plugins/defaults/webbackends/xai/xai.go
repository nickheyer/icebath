package xai

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/xai/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/xai/hosted"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/xai/web"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	web.Register(registries.Web, registries.Provider, registries.Credentials, hosted.Chooser{Providers: registries.Provider,
		Creds: registries.Credentials, Models: registries.Models, Tool: web.Tool})
}
