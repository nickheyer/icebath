package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Names of the two apps, which their sessions record as their source: a bot that hears over a socket, and an app of the organisation's
// own that WeCom posts messages to
const (
	Name         = "wecom"
	CallbackName = "wecom_callback"
)

// Settings each profile has for its bot in WeCom
const (
	Key = gatewayconfig.Key + "." + Name
	// What the bot is registered as, and its secret. Without them a bot is made by a code scanned with WeCom, and what that gives is
	// kept in the profile's folder
	BotID  = Key + ".bot_id"
	Secret = Key + ".secret"
	// Address of the socket the bot hears on
	SocketURL = Key + ".websocket_url"
	// How long the rest of a message WeCom sends in parts is waited for, and how long after a part that filled a whole message
	TextWait     = Key + ".text_batch_delay"
	LongTextWait = Key + ".text_batch_split_delay"
)

// Settings each profile has for the apps of its organisations in WeCom
const (
	CallbackKey = gatewayconfig.Key + "." + CallbackName
	// The organisation, the app's secret and the number of the app in it
	CorpID     = CallbackKey + ".corp_id"
	CorpSecret = CallbackKey + ".corp_secret"
	AgentID    = CallbackKey + ".agent_id"
	// What WeCom's posts are signed and encrypted with
	Token  = CallbackKey + ".token"
	AESKey = CallbackKey + ".encoding_aes_key"
	// Address and port of this computer WeCom's posts are taken on, and the path of the address
	Listen = CallbackKey + ".listen"
	Path   = CallbackKey + ".path"
	// Address of WeCom's API
	APIURL = CallbackKey + ".api_url"
	// Other apps whose posts the same address takes, each by a name the profile gives it
	Apps = CallbackKey + ".apps"
)

// Fields of one of the other apps, the same as the settings of the first
const (
	AppCorpID     = "corp_id"
	AppCorpSecret = "corp_secret"
	AppAgentID    = "agent_id"
	AppToken      = "token"
	AppAESKey     = "encoding_aes_key"
)

// Addresses of WeCom's socket for bots and of its API for apps
const (
	DefaultSocketURL = "wss://openws.work.weixin.qq.com"
	DefaultAPIURL    = "https://qyapi.weixin.qq.com"
)
