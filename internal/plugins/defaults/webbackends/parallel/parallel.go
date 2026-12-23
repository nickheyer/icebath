package parallel

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/parallel/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/parallel/web"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	web.Register(registries.Web)
}
