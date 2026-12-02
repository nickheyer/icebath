package email

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/email/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/email/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/email/security"
)

// Email: a mailbox of the profile's own, read over IMAP and answered over SMTP, each sender a chat of their own
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	security.Register(registries.Security)
}
