package matrix

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/matrix/gateway"
)

// Matrix: an account of the profile's own on a Matrix homeserver, in direct chats and rooms, with encrypted rooms read and written as
// any other
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	gateway.Register(registries.Gateway)
}
