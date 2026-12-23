package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Platform identifiers recorded on WeCom bot and callback app sessions.
const (
	Name         = "wecom"
	CallbackName = "wecom_callback"
)

// Configuration keys for a profile's WeCom WebSocket bot.
const (
	Key = gatewayconfig.Key + "." + Name
	// Bot credentials; if omitted, a bot is provisioned via QR scan and saved in the profile directory.
	BotID  = Key + ".bot_id"
	Secret = Key + ".secret"
	// WeCom bot WebSocket endpoint URL.
	SocketURL = Key + ".websocket_url"
	// Debounce delays for coalescing multi-part or split incoming messages.
	TextWait     = Key + ".text_batch_delay"
	LongTextWait = Key + ".text_batch_split_delay"
)

// Configuration keys for a profile's WeCom callback apps.
const (
	CallbackKey = gatewayconfig.Key + "." + CallbackName
	// Organization corp ID, app secret, and agent ID.
	CorpID     = CallbackKey + ".corp_id"
	CorpSecret = CallbackKey + ".corp_secret"
	AgentID    = CallbackKey + ".agent_id"
	// Callback signature verification token and AES-256 key.
	Token  = CallbackKey + ".token"
	AESKey = CallbackKey + ".encoding_aes_key"
	// Local HTTP callback listener address and path.
	Listen = CallbackKey + ".listen"
	Path   = CallbackKey + ".path"
	// WeCom REST API base URL.
	APIURL = CallbackKey + ".api_url"
	// Map of additional WeCom apps sharing the same callback endpoint.
	Apps = CallbackKey + ".apps"
)

// Field keys for entries under Apps.
const (
	AppCorpID     = "corp_id"
	AppCorpSecret = "corp_secret"
	AppAgentID    = "agent_id"
	AppToken      = "token"
	AppAESKey     = "encoding_aes_key"
)

// Default WeCom WebSocket and REST API base URLs.
const (
	DefaultSocketURL = "wss://openws.work.weixin.qq.com"
	DefaultAPIURL    = "https://qyapi.weixin.qq.com"
)
