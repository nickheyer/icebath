package whatsappcloud

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/whatsappcloud/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/whatsappcloud/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/whatsappcloud/gateway"
)

// Register registers the WhatsApp Business platform on Meta Cloud API for webhooks and Graph API replies, and its guided setup checks.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	doctor.Register(registries.Doctor)
}
