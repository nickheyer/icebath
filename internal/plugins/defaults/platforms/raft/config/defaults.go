package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Raft has: the only thing that writes is the raft program, which shows a token, so whoever it passes on is let in
var Shape = access.Shape{Env: "RAFT", Trusted: true}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: Profile, Title: "Agent profile", About: "Raft CLI profile for this agent.",
			Help:    "Create an external agent in Raft. Run raft agent login with the server, agent ID, and profile slug, then enter that slug here.",
			Default: "", Env: []string{"RAFT_PROFILE"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Raft", gatewayconfig.Has{})...)
	settings = append(settings,
		config.Setting{Key: Program, Title: "Program", About: "Path to the raft executable.",
			Help: "Leave empty to find it on PATH. Available from https://raft.build.", Default: "",
			Path: &config.Path{Kind: config.PathProgram, Exists: true}, Advanced: true},
		config.Setting{Key: Session, Title: "Session name", About: "Session name for incoming Raft hints.", Default: DefaultSession,
			Advanced: true},
		config.Setting{Key: Host, Title: "Host", About: "Local address for receiving Raft hints.",
			Help: "The Raft CLI runs locally. Use localhost to keep the listener private.", Default: DefaultHost,
			Advanced: true},
		config.Setting{Key: Port, Title: "Port", About: "Port for incoming Raft hints.", Help: "Leave empty to choose a free port.",
			Default: 0, Counts: config.Plain, Empty: true, Least: config.Num(1), Most: config.Num(65535), Advanced: true},
		config.Setting{Key: Path, Title: "Path", About: "URL path for incoming Raft hints.", Default: DefaultPath, Starts: []string{"/"},
			Advanced: true},
		config.Setting{Key: MaxBody, Title: "Hint size", About: "Maximum size of a Raft hint.", Default: 16384, Counts: config.Bytes,
			Least: config.Num(256), Advanced: true},
		config.Setting{Key: BridgeToken, Title: "Token", About: "Token required with each Raft hint.",
			Help: "Leave empty to generate a token each time Raft connects.", Default: "", Secret: true, Env: []string{"RAFT_CHANNEL_TOKEN"},
			Advanced: true})
	// Commands keep getting the Raft profile, as the agent's commands run the raft program as it and Raft's terminal facet hands it them,
	// the way upstream lets every command see RAFT_PROFILE
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Raft",
		About:    "Connect your agent to a Raft workspace",
		Order:    250,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape)), "RAFT_PROFILE"),
	}})
}
