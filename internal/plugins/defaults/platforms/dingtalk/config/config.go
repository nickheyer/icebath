package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "dingtalk"

// Settings each profile has for its robot in DingTalk
const (
	Key = gatewayconfig.Key + "." + Name
	// What the robot's app is registered as: its client id, also called the app key, and its secret
	ClientID     = Key + ".client_id"
	ClientSecret = Key + ".client_secret"
	// Code of the robot, which is the client id unless the app's robot has one of its own
	RobotCode = Key + ".robot_code"
	// Template of the card a reply is shown in while it is written, without which replies are posted whole
	CardTemplate = Key + ".card_template_id"
	// Addresses of DingTalk's open platform, the newer one and the older one files are uploaded to
	APIURL  = Key + ".api_url"
	OAPIURL = Key + ".oapi_url"
)

// Addresses of DingTalk's own open platform, which the profile's may stand in for
const (
	DefaultAPIURL  = "https://api.dingtalk.com"
	DefaultOAPIURL = "https://oapi.dingtalk.com"
)
