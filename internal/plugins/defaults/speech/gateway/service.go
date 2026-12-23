package gateway

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/speech"
)

// registerService exposes messaging platforms and their preferred voice-note formats to the speech registry.
func registerService(registry *speech.Registry, host *gateway.Gateway) {
	registry.Register(chats{gateway: host})
}

// chats adapts gateway.Gateway to the speech service platform interface.
type chats struct {
	gateway *gateway.Gateway
}

// Platforms do not provide TTS voices, STT recognizers, or wake engines.
func (chats) Voices(*config.Config) []speech.Voice           { return nil }
func (chats) Recognizers(*config.Config) []speech.Recognizer { return nil }
func (chats) Engines(*config.Config) []speech.Engine         { return nil }

// ChatApps returns config options for all registered messaging platforms.
func (c chats) ChatApps(cfg *config.Config) []config.Option {
	return c.gateway.Options(cfg)()
}

// VoiceFormat returns the voice-note container format preferred by app.
func (c chats) VoiceFormat(cfg *config.Config, app string) string {
	platform, _ := c.gateway.Platform(cfg, app)
	return platform.VoiceFormat
}
