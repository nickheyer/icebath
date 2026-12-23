package sms

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/sms/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/sms/gateway"
)

// Register registers the SMS config and gateway platform for Twilio messaging.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
