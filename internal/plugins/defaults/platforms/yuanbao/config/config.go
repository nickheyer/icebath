package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "yuanbao"

// Settings each profile has for Tencent Yuanbao
const (
	Key = gatewayconfig.Key + "." + Name
	// What the bot signs in with: the id of its app and the secret that goes with it
	AppID     = Key + ".app_id"
	AppSecret = Key + ".app_secret"
	// Account the bot writes as, for a bot whose sign-in names none
	BotID = Key + ".bot_id"
	// Where the bot's socket is, where it signs in and keeps files, and which of Yuanbao's environments its requests go to
	SocketURL = Key + ".ws_url"
	APIDomain = Key + ".api_domain"
	RouteEnv  = Key + ".route_env"
)

const (
	DefaultSocketURL = "wss://bot-wss.yuanbao.tencent.com/wss/connection"
	DefaultAPIDomain = "https://bot.yuanbao.tencent.com"
)
