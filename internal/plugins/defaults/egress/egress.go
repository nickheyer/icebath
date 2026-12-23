package egress

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy"
)

func Register(registries *plugins.Registries) {
	ironproxy.Register(registries)
}
