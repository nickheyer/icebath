package qqbot

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/qqbot/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/qqbot/gateway"
)

// Register registers QQ bot configuration and gateway support.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
