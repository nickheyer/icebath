package config

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Shape defines SimpleX Chat access capabilities.
var Shape = access.Shape{Env: "SIMPLEX", Groups: true, Mentions: true, Roles: true, ID: "a contact number from simplex-chat"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: SocketURL, Title: "Address", About: "simplex-chat WebSocket URL.",
			Help: "Run simplex-chat -p 5225 locally so file paths are accessible. Set this to " + UsualSocketURL +
				".", Default: "", Starts: []string{"ws://", "wss://"}, Env: []string{"SIMPLEX_WS_URL"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "SimpleX", gatewayconfig.Has{Reactions: true, Quotes: true})...)
	settings = append(settings, config.Setting{Key: AutoAccept, Title: "Accept contacts", About: "Automatically accept contact requests.",
		Help: "Access rules still apply.", Default: false, Env: []string{"SIMPLEX_AUTO_ACCEPT"}})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "SimpleX",
		About:    "Your SimpleX Chat profile",
		Order:    85,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
