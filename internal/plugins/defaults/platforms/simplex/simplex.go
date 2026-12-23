package simplex

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/simplex/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/simplex/gateway"
)

// Register registers SimpleX Chat configuration and gateway support.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
