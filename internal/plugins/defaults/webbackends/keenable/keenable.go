package keenable

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/keenable/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/keenable/web"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	web.Register(registries.Web)
}
