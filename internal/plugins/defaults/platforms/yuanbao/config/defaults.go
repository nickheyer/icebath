package config

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Shape defines access control options for Yuanbao: groups, @mentions, and the owner role for the bot creator.
var Shape = access.Shape{Env: "YUANBAO", Groups: true, Mentions: true, Roles: true, ID: "a Yuanbao account ID"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: AppID, Title: "App ID", About: "Yuanbao bot app ID.",
			Help: "In Yuanbao, open Pai, My Bot. Create a bot and copy its app ID and secret.", Default: "",
			Env: []string{"YUANBAO_APP_ID"}},
		{Key: AppSecret, Title: "App secret", About: "Bot app secret.", Default: "", Secret: true,
			Env: []string{"YUANBAO_APP_SECRET"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Yuanbao", gatewayconfig.Has{Quotes: true})...)
	settings = append(settings,
		config.Setting{Key: BotID, Title: "Bot account", About: "Account ID used to send bot messages.",
			Help: "Usually provided at sign-in. Set only if Yuanbao omits it.", Default: "",
			Empty: true, Env: []string{"YUANBAO_BOT_ID"}, Advanced: true},
		config.Setting{Key: SocketURL, Title: "Socket address", About: "WebSocket URL for incoming messages.", Default: DefaultSocketURL,
			Starts: []string{"ws://", "wss://"}, Advanced: true},
		config.Setting{Key: APIDomain, Title: "Service address", About: "Bot authentication service URL.", Default: DefaultAPIDomain,
			Starts: []string{"http://", "https://"}, Advanced: true},
		config.Setting{Key: RouteEnv, Title: "Service route", About: "Yuanbao environment for API requests.",
			Help: "Leave empty to use the production service.", Default: "", Empty: true, Advanced: true})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Yuanbao",
		About:    "Your Tencent Yuanbao bot",
		Order:    165,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
