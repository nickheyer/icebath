package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Yuanbao has: groups where people name the bot, and the role of owner for whoever made the bot
var Shape = access.Shape{Env: "YUANBAO", Groups: true, Mentions: true, Roles: true, ID: "the account id that Yuanbao gives a person"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: AppID, Title: "App id", About: "The app id of your Yuanbao bot.",
			Help: "In the Yuanbao app, open Pai, then My Bot, make a bot there and copy its app id and secret.", Default: "",
			Env: []string{"YUANBAO_APP_ID"}},
		{Key: AppSecret, Title: "App secret", About: "The secret that goes with the app id.", Default: "", Secret: true,
			Env: []string{"YUANBAO_APP_SECRET"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Yuanbao", gatewayconfig.Has{Quotes: true})...)
	settings = append(settings,
		config.Setting{Key: BotID, Title: "Bot account", About: "The account that the bot writes as.",
			Help: "Yuanbao names it when the bot signs in, so set it only for a bot that Yuanbao names none for.", Default: "",
			Zero: "From sign-in", Env: []string{"YUANBAO_BOT_ID"}, Advanced: true},
		config.Setting{Key: SocketURL, Title: "Socket address", About: "The address of the socket that the bot hears on.", Default: DefaultSocketURL,
			Starts: []string{"ws://", "wss://"}, Advanced: true},
		config.Setting{Key: APIDomain, Title: "Service address", About: "The address of the service that signs the bot in.", Default: DefaultAPIDomain,
			Starts: []string{"http://", "https://"}, Advanced: true},
		config.Setting{Key: RouteEnv, Title: "Service route", About: "Which of Yuanbao's environments the bot's requests go to.",
			Help: "Leave it as it is for the service everyone uses.", Default: "", Zero: "Usual service", Advanced: true})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Yuanbao",
		About:    "A bot of yours in Tencent Yuanbao",
		Order:    165,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
