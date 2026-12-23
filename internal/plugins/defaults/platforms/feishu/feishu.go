package feishu

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/feishu/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/feishu/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/feishu/tools"
)

// Register registers the Feishu/Lark platform plugin (WebSocket or webhook events, chat/document replies, and doc/comment tools).
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
	tools.Register(registries.Tools, registries.Gateway)
}
