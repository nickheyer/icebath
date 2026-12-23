package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Platform identifier recorded as the session source.
const Name = "mattermost"

// Profile settings for the Mattermost bot.
const (
	Key = gatewayconfig.Key + "." + Name
	// Mattermost server URL and bot account access token.
	URL   = Key + ".url"
	Token = Key + ".token"
	// Public base URL, local listen address, and URL path for interactive button and slash command webhooks.
	PublicURL     = Key + ".public_url"
	ActionsListen = Key + ".actions_listen"
	ActionsPath   = Key + ".actions_path"
)

// Default URL path for interactive Mattermost action webhooks.
const DefaultActionsPath = "/mattermost/actions"
