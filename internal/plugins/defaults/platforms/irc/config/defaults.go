package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access IRC has: channels, a nick people call, other bots, and nicks for ids
var Shape = access.Shape{Env: "IRC", Groups: true, Mentions: true, Bots: true,
	ID: "a nickname (anyone can claim it unless the network protects it)"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: Server, Title: "Server", About: "IRC server hostname.", Default: "",
			Env: []string{"IRC_SERVER"}},
		{Key: Nickname, Title: "Nick", About: "Agent's IRC nickname.", Default: "", Env: []string{"IRC_NICKNAME"}},
		{Key: Channels, Title: "Channels", About: "Channels to join on connection.",
			Help: "Include # at the start of each channel name.", Default: []string{}, Entry: &config.Entry{Noun: "channel"},
			Env: []string{"IRC_CHANNEL"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "IRC", gatewayconfig.Has{Reactions: true})...)
	settings = append(settings,
		config.Setting{Key: Port, Title: "Port", About: "IRC server port.", Default: 6697, Counts: config.Plain,
			Least: config.Num(1), Most: config.Num(65535), Env: []string{"IRC_PORT"}},
		config.Setting{Key: TLS, Title: "Encrypted", About: "Encrypt the connection to the server.", Default: true,
			Env: []string{"IRC_USE_TLS"}},
		config.Setting{Key: NickServPassword, Title: "NickServ", About: "NickServ password for your nickname.", Default: "",
			Secret: true, Env: []string{"IRC_NICKSERV_PASSWORD"}},
		config.Setting{Key: ServerPassword, Title: "Server password", About: "Server password, if required.", Default: "",
			Secret: true, Env: []string{"IRC_SERVER_PASSWORD"}, Advanced: true},
		config.Setting{Key: LineLength, Title: "Line length", About: "Maximum reply length per line.",
			Help: "IRC limits lines to 512 bytes, including sender information. Longer replies are split.", Default: 400,
			Counts: config.Bytes, Least: config.Num(64), Most: config.Num(450), Env: []string{"IRC_MAX_MESSAGE_LENGTH"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "IRC",
		About:    "Your IRC connection",
		Order:    210,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
