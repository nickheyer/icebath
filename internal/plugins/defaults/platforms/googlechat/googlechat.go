package googlechat

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/googlechat/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/googlechat/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/googlechat/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/googlechat/terminal"
)

// Register registers the Google Chat platform plugin (Pub/Sub or HTTP webhook delivery and project env management) and its guided
// setup check.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	terminal.Register(registries.Terminal)
	doctor.Register(registries.Doctor)
}
