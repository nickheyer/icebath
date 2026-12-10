package email

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/email/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/email/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/email/security"
)

// Register registers the Email platform plugin (IMAP polling and SMTP sending, one DM chat per sender).
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	security.Register(registries.Security)
}
