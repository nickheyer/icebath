package signal

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/signal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/signal/gateway"
)

// Signal: an account a signal-cli of the person's own is signed in to, whose HTTP API icebath reads messages from and sends through
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Speech.Host())
}
