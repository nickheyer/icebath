package gateway

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/gateway/gateway"
)

// Package gateway bridges messaging platforms and speech services for voice messages and live audio.
func Register(registries *plugins.Registries) {
	gateway.Register(registries.Gateway, registries.Speech.Host())
	registerService(registries.Speech, registries.Gateway.Host())
}
