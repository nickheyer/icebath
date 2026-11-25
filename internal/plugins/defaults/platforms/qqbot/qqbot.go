package qqbot

import (
	"github.com/nickheyer/icebath/internal/plugins"
	"github.com/nickheyer/icebath/internal/plugins/defaults/platforms/qqbot/config"
	"github.com/nickheyer/icebath/internal/plugins/defaults/platforms/qqbot/gateway"
)

// QQ: a bot of the profile's own on QQ's open platform, in chats with one person, groups and channels
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
