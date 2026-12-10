package matrix

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/matrix/gateway"
)

// Registers Matrix config and homeserver sync gateway.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
