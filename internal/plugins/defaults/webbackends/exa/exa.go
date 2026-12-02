package exa

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/exa/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/exa/web"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	web.Register(registries.Web)
}
