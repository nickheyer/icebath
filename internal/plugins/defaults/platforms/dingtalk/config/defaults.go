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
		{Key: ClientID, Title: "Client id", About: "The client id of the app that the robot belongs to, also called its app key.",
			Help: "It is under Credentials of your app in the DingTalk developer console.", Default: "",
			Env: []string{"DINGTALK_CLIENT_ID"}},
		{Key: ClientSecret, Title: "Client secret", About: "The client secret of the app.", Default: "", Secret: true,
			Env: []string{"DINGTALK_CLIENT_SECRET"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "DingTalk", gatewayconfig.Has{Reactions: true, ReactionsOn: true,
		Tier: gatewayconfig.TierLow})...)
	settings = append(settings,
		config.Setting{Key: CardTemplate, Title: "Card template",
			About: "The template of the card that a reply is shown in while it is written.",
			Help: "Make an AI card template with a text field named content in the DingTalk card builder and put its id here. Replies " +
				"are posted whole without one.", Default: "", Empty: true, Env: []string{"DINGTALK_CARD_TEMPLATE_ID"}},
		config.Setting{Key: RobotCode, Title: "Robot code", About: "The code of the robot, where it differs from the client id.",
			Default: "", Empty: true, Follows: ClientID, Env: []string{"DINGTALK_ROBOT_CODE"}, Advanced: true},
		config.Setting{Key: APIURL, Title: "Address", About: "The address of DingTalk's open platform.", Default: DefaultAPIURL,
			Starts: []string{"http://", "https://"}, Env: []string{"DINGTALK_API_URL"}, Advanced: true},
		config.Setting{Key: OAPIURL, Title: "Upload address", About: "The address that files are uploaded to.", Default: DefaultOAPIURL,
			Starts: []string{"http://", "https://"}, Env: []string{"DINGTALK_OAPI_URL"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "DingTalk",
		About:    "A robot of yours in DingTalk",
		Order:    140,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
