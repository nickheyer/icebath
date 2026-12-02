package simplex

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/simplex/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/simplex/gateway"
)

// SimpleX: a profile of the person's own in SimpleX Chat, through the simplex-chat program running on this computer
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
