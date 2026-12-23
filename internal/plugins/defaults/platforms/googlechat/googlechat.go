package googlechat

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/googlechat/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/googlechat/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/googlechat/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/googlechat/terminal"
)

// Register registers the Google Chat platform plugin (Pub/Sub or HTTP webhook delivery and project env management) and its guided
// setup check.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	terminal.Register(registries.Terminal)
	doctor.Register(registries.Doctor)
}
