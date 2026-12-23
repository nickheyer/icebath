package bluebubbles

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/bluebubbles/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/bluebubbles/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/bluebubbles/gateway"
)

// Register registers the BlueBubbles (iMessage) platform, its configuration, and its guided setup checks.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	doctor.Register(registries.Doctor)
}
