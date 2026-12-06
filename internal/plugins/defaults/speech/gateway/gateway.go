package gateway

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/gateway/gateway"
)

// Speech of the chat apps: the chats hear voice messages and rooms and read replies aloud through the services of speech, and speech
// hears of the apps there are and the kind of file each plays as a voice message
func Register(registries *plugins.Registries) {
	gateway.Register(registries.Gateway, registries.Speech.Host())
	registerService(registries.Speech, registries.Gateway.Host())
}
