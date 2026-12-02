package sms

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/sms/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/sms/gateway"
)

// SMS: a phone number of the profile's Twilio account, whose text messages Twilio posts to icebath and which answers through Twilio
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
