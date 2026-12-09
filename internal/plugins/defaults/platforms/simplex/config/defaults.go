package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access SimpleX has: groups whose members hold roles and can name the profile, and people known by the number the program
// gives each contact, as SimpleX itself gives nobody an id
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
