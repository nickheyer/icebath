package googlechat

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/googlechat/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/googlechat/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/googlechat/terminal"
)

// Google Chat: a Chat app of the profile's own in Google Workspace, which reads what people write through a Pub/Sub subscription or
// an address Google posts to, and its own variable of the project kept from the agent's commands
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	terminal.Register(registries.Terminal)
}
