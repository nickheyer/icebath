package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access SimpleX has: groups whose members hold roles and can name the profile, and people known by the number the program
// gives each contact, as SimpleX itself gives nobody an id
var Shape = access.Shape{Env: "SIMPLEX", Groups: true, Mentions: true, Roles: true, ID: "the number simplex-chat gives a contact"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: SocketURL, Title: "Address", About: "The address that the simplex-chat program listens on.",
			Help: "Start it with simplex-chat -p 5225 on this computer, as it hands files over by their paths, then set " + UsualSocketURL +
				" here.", Default: "", Starts: []string{"ws://", "wss://"}, Env: []string{"SIMPLEX_WS_URL"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "SimpleX", gatewayconfig.Has{Reactions: true, Quotes: true})...)
	settings = append(settings, config.Setting{Key: AutoAccept, Title: "Accept contacts", About: "Take whoever asks to connect as a contact.",
		Help: "Who may write to the agent is still decided by the settings below.", Default: false, Env: []string{"SIMPLEX_AUTO_ACCEPT"}})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "SimpleX",
		About:    "A profile of yours in SimpleX Chat",
		Order:    85,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
