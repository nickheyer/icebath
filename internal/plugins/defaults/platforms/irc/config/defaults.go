package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access IRC has: channels, a nick people call, other bots, and nicks for ids
var Shape = access.Shape{Env: "IRC", Groups: true, Mentions: true, Bots: true,
	ID: "a nick, which anyone can take unless the network guards it"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: Server, Title: "Server", About: "The server of the IRC network.", Help: "Such as irc.libera.chat.", Default: "",
			Env: []string{"IRC_SERVER"}},
		{Key: Nickname, Title: "Nick", About: "The nick that the agent goes by.", Default: "", Env: []string{"IRC_NICKNAME"}},
		{Key: Channels, Title: "Channels", About: "The channels that are joined once connected.",
			Help: "Each starts with a hash, such as #icebath.", Default: []string{}, Entry: &config.Entry{Noun: "channel"},
			Env: []string{"IRC_CHANNEL"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "IRC", gatewayconfig.Has{Reactions: true})...)
	settings = append(settings,
		config.Setting{Key: Port, Title: "Port", About: "The port that the server listens on.", Default: 6697, Counts: config.Plain,
			Least: config.Num(1), Most: config.Num(65535), Env: []string{"IRC_PORT"}},
		config.Setting{Key: TLS, Title: "Encrypted", About: "Encrypt the connection to the server.", Default: true,
			Env: []string{"IRC_USE_TLS"}},
		config.Setting{Key: NickServPassword, Title: "NickServ", About: "The password that NickServ knows your nick by.", Default: "",
			Secret: true, Env: []string{"IRC_NICKSERV_PASSWORD"}},
		config.Setting{Key: ServerPassword, Title: "Server password", About: "The password of the server, when it asks for one.", Default: "",
			Secret: true, Env: []string{"IRC_SERVER_PASSWORD"}, Advanced: true},
		config.Setting{Key: LineLength, Title: "Line length", About: "The most of an answer that one line carries before the next.",
			Help: "A line the server passes on holds who it is from as well, and the server cuts what is past 512 bytes.", Default: 400,
			Counts: config.Bytes, Least: config.Num(64), Most: config.Num(450), Env: []string{"IRC_MAX_MESSAGE_LENGTH"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "IRC",
		About:    "A nick on an IRC network",
		Order:    210,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
