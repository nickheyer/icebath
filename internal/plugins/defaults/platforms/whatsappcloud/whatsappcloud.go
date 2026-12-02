package whatsappcloud

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsappcloud/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsappcloud/gateway"
)

// WhatsApp Business: a number on Meta's Cloud API, whose messages Meta posts to icebath and which answers through the Graph API
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
