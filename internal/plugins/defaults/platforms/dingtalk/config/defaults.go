package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access DingTalk has: group chats, names people call the robot by, and the ids an organisation gives its staff
var Shape = access.Shape{Env: "DINGTALK", Groups: true, Mentions: true, ID: "the staff id your organisation gives a person"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: ClientID, Title: "Client ID", About: "App client ID, also called the app key.",
			Help: "Find it under Credentials in the DingTalk developer console.", Default: "",
			Env: []string{"DINGTALK_CLIENT_ID"}},
		{Key: ClientSecret, Title: "Client secret", About: "App client secret.", Default: "", Secret: true,
			Env: []string{"DINGTALK_CLIENT_SECRET"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "DingTalk", gatewayconfig.Has{Reactions: true, ReactionsOn: true,
		Tier: gatewayconfig.TierLow})...)
	settings = append(settings,
		config.Setting{Key: CardTemplate, Title: "Card template",
			About: "Card template ID for streaming replies.",
			Help:  "Create an AI card template with a text field named content. Enter its ID here. Leave empty to send replies only when complete.", Default: "", Empty: true, Env: []string{"DINGTALK_CARD_TEMPLATE_ID"}},
		config.Setting{Key: RobotCode, Title: "Robot code", About: "Robot code, if different from the client ID.",
			Default: "", Empty: true, Follows: ClientID, Env: []string{"DINGTALK_ROBOT_CODE"}, Advanced: true},
		config.Setting{Key: APIURL, Title: "Address", About: "DingTalk API base URL.", Default: DefaultAPIURL,
			Starts: []string{"http://", "https://"}, Env: []string{"DINGTALK_API_URL"}, Advanced: true},
		config.Setting{Key: OAPIURL, Title: "Upload address", About: "File upload API URL.", Default: DefaultOAPIURL,
			Starts: []string{"http://", "https://"}, Env: []string{"DINGTALK_OAPI_URL"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "DingTalk",
		About:    "Your DingTalk bot",
		Order:    140,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
