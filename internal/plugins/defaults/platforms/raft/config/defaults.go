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
		{Key: Profile, Title: "Agent profile", About: "The profile of the raft program that your agent takes part as.",
			Help:    "Make an external agent in Raft, then run raft agent login with its server, its agent id and a profile slug. Enter the slug here.",
			Default: "", Env: []string{"RAFT_PROFILE"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Raft", gatewayconfig.Has{})...)
	settings = append(settings,
		config.Setting{Key: Program, Title: "Program", About: "Where the raft program is on this computer.",
			Help: "Leave it as it is to have it found among your programs. It comes from https://raft.build.", Default: "",
			Path: &config.Path{Kind: config.PathProgram, Exists: true}, Advanced: true},
		config.Setting{Key: Session, Title: "Session name", About: "The name of the session that hints from Raft belong to.", Default: DefaultSession,
			Advanced: true},
		config.Setting{Key: Host, Title: "Host", About: "The address of this computer that hints from Raft arrive at.",
			Help: "Hints come from the raft program on this computer, so the address of this computer alone is the safe one.", Default: DefaultHost,
			Advanced: true},
		config.Setting{Key: Port, Title: "Port", About: "The port that hints from Raft arrive at.", Help: "Empty takes a free port.",
			Default: 0, Counts: config.Plain, Empty: true, Least: config.Num(1), Most: config.Num(65535), Advanced: true},
		config.Setting{Key: Path, Title: "Path", About: "The path that hints from Raft are sent to.", Default: DefaultPath, Starts: []string{"/"},
			Advanced: true},
		config.Setting{Key: MaxBody, Title: "Hint size", About: "The most that one hint from Raft may weigh.", Default: 16384, Counts: config.Bytes,
			Least: config.Num(256), Advanced: true},
		config.Setting{Key: BridgeToken, Title: "Token", About: "What the raft program shows with each hint.",
			Help: "Leave it as it is to have one made each time Raft connects.", Default: "", Secret: true, Env: []string{"RAFT_CHANNEL_TOKEN"},
			Advanced: true})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Raft",
		About:    "A Raft workspace your agent takes part in",
		Order:    250,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
