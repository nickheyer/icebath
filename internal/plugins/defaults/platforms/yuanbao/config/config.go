package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the platform identifier recorded on Yuanbao sessions.
const Name = "yuanbao"

// Configuration keys for Tencent Yuanbao.
const (
	Key = gatewayconfig.Key + "." + Name
	// Bot app ID and secret for authentication.
	AppID     = Key + ".app_id"
	AppSecret = Key + ".app_secret"
	// Fallback bot account ID used when sign-in does not return an account ID.
	BotID = Key + ".bot_id"
	// WebSocket endpoint, auth/resource API domain, and optional route environment header.
	SocketURL = Key + ".ws_url"
	APIDomain = Key + ".api_domain"
	RouteEnv  = Key + ".route_env"
)

const (
	DefaultSocketURL = "wss://bot-wss.yuanbao.tencent.com/wss/connection"
	DefaultAPIDomain = "https://bot.yuanbao.tencent.com"
)
