package feishu

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/feishu/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/feishu/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/feishu/tools"
)

// Feishu and Lark: a bot of the profile's own, which hears over a socket it keeps open or posts Feishu sends, and answers in chats,
// document comments and meeting invitations, with tools that read documents and work with the comments on them
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	tools.Register(registries.Tools, registries.Gateway)
}
