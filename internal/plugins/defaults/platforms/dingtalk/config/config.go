package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the platform identifier recorded in session metadata.
const Name = "dingtalk"

// DingTalk platform configuration keys.
const (
	Key = gatewayconfig.Key + "." + Name
	// App client ID (app key) and client secret.
	ClientID     = Key + ".client_id"
	ClientSecret = Key + ".client_secret"
	// Robot code (defaults to client ID when omitted).
	RobotCode = Key + ".robot_code"
	// AI card template ID for streaming replies (replies are sent once complete if empty).
	CardTemplate = Key + ".card_template_id"
	// DingTalk API and legacy file-upload API base URLs.
	APIURL  = Key + ".api_url"
	OAPIURL = Key + ".oapi_url"
)

// Default DingTalk API base URLs.
const (
	DefaultAPIURL  = "https://api.dingtalk.com"
	DefaultOAPIURL = "https://oapi.dingtalk.com"
)
