package whatsapp

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsapp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsapp/gateway"
)

// Register adds the WhatsApp Web linked-device platform and registers ffmpeg media conversion via speech host.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway, registries.Speech.Host())
}
