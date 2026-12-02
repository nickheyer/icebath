package whatsapp

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsapp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsapp/gateway"
)

// WhatsApp: the person's own account, or one kept for the agent, linked as a device the way WhatsApp Web is. The speech of the computer
// makes the moving pictures and videos it sends into ones WhatsApp plays
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Speech.Host())
}
