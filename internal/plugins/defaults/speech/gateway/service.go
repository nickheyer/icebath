package gateway

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/speech"
)

// Speech hears of the chat apps there are, so its settings name every app where they keep something for each, and of the kind of file
// each plays as a voice message, so what it reads aloud for an app is made one
func registerService(registry *speech.Registry, host *gateway.Gateway) {
	registry.Register(chats{gateway: host})
}

// The chat apps as speech asks after them
type chats struct {
	gateway *gateway.Gateway
}

// The chat apps bring no voices, recognizers or wake engines
func (chats) Voices(*config.Config) []speech.Voice           { return nil }
func (chats) Recognizers(*config.Config) []speech.Recognizer { return nil }
func (chats) Engines(*config.Config) []speech.Engine         { return nil }

// Every chat app of the profile, by the name its sessions record as their source
func (c chats) ChatApps(cfg *config.Config) []config.Option {
	return c.gateway.Options(cfg)()
}

// The kind of file the app plays as a voice message, as the app itself says
func (c chats) VoiceFormat(cfg *config.Config, app string) string {
	platform, _ := c.gateway.Platform(cfg, app)
	return platform.VoiceFormat
}
