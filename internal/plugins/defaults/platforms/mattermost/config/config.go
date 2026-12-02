package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "mattermost"

// Settings each profile has for its bot on a Mattermost server
const (
	Key = gatewayconfig.Key + "." + Name
	// Address of the server, and the access token of the bot's account
	URL   = Key + ".url"
	Token = Key + ".token"
	// Address the server reaches this computer at, which the slash commands of the bot and the presses of its buttons are posted to;
	// the address and port of this computer those posts are taken on, the API's own when none; and the path of that address
	PublicURL     = Key + ".public_url"
	ActionsListen = Key + ".actions_listen"
	ActionsPath   = Key + ".actions_path"
)

// Path of the address the posts of the server are taken at, where the profile names none
const DefaultActionsPath = "/mattermost/actions"
