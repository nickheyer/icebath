package config

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Shape is the access control shape for connector chats. The connector admits each author before delivery, so local allowlists and
// pairing do not apply.
var Shape = access.Shape{Env: "CONNECTOR", Groups: true, Mentions: true, Bots: true, Trusted: true, ID: "a chat app user ID"}

func Register(cfg *config.Config) {
	web := []string{"http://", "https://"}
	previews := config.Options(
		config.Option{Value: PreviewDefault, Title: "Slack default", About: "Leave the choice to Slack"},
		config.Option{Value: PreviewOn, Title: "Show", About: "Always show previews"},
		config.Option{Value: PreviewOff, Title: "Hide", About: "Never show previews"},
	)
	settings := []config.Setting{
		{Key: URL, Title: "Relay URL", About: "Address of the relay connector this agent dials.",
			Help:    "Accepts http, https, ws and wss addresses. The link always dials the /relay path on that host.",
			Default: "", Starts: []string{"http://", "https://", "ws://", "wss://"}, Env: []string{"GATEWAY_RELAY_URL"}},
		{Key: AllowDirect, Title: "Direct apps alongside", About: "Keep chat apps this agent connects itself running next to the connector.",
			Help:    "A relay URL set in the environment means the connector carries every chat, so other chat apps stay off unless this is on.",
			Default: false, Env: []string{"GATEWAY_RELAY_ALLOW_DIRECT_PLATFORMS"}, Advanced: true},
		{Key: Platforms, Title: "Fronted apps", About: "Chat apps the connector carries for this agent, in order.",
			Help:    "The first app answers chats that have not written yet. Leave this blank to let the connector choose.",
			Default: []string{}, Entry: &config.Entry{Noun: "app"}, Split: config.SplitCommas, Ordered: true, Env: []string{"GATEWAY_RELAY_PLATFORMS"}},
		{Key: Bots, Title: "Shared bots", About: "Shared bot account behind each fronted app.",
			Help:    "The bot ID tells the connector which bot answers. A username or phone number lets people open a chat with it.",
			Default: map[string]any{}, Empty: true, Env: []string{"GATEWAY_RELAY_BOT_IDS"},
			Entry: &config.Entry{Noun: "app", Name: "App", Fields: []config.Setting{
				{Key: BotID, Title: "Bot ID", About: "Account ID of the shared bot.", Default: "", Empty: true},
				{Key: Username, Title: "Username", About: "Username people message, used for Telegram links.", Default: "", Empty: true},
				{Key: Phone, Title: "Phone number", About: "Number people message, used for WhatsApp links.", Default: "", Empty: true},
			}}},
		{Key: Profiles, Title: "Routed profiles", About: "Other profiles the connector may hand chats to, by name.",
			Help:    "A connector serving several agents names the profile each chat belongs to. Chats naming a profile not listed here stay in this one. Use * for any.",
			Default: []string{}, Entry: &config.Entry{Noun: "profile"}, Split: config.SplitCommas, Advanced: true},
		{Key: Display, Title: "Display name", About: "Name the shared bot shows before replies from this agent.",
			Help:    "Used when several agents answer in one chat. At most 64 characters are sent.",
			Default: "", Empty: true, Env: []string{"GATEWAY_RELAY_DISPLAY_NAME"}},
		{Key: ID, Title: "Agent ID", About: "Identity this agent presents to the connector.",
			Help:    "Leave this blank to use an ID based on the name of this computer.",
			Default: "", Empty: true, Env: []string{"GATEWAY_RELAY_ID"}},
		{Key: Secret, Title: "Agent secret", About: "Secret the connector issued to this agent.",
			Help:    "Leave this blank to request one automatically with the identity token settings.",
			Default: "", Empty: true, Secret: true, Env: []string{"GATEWAY_RELAY_SECRET"}},
		{Key: TokenURL, Title: "Identity token URL", About: "Where this agent gets the token the connector checks before issuing a secret.",
			Help:    "With a client ID and secret this uses the OAuth client credentials grant. Without both, a plain request must return the token.",
			Default: "", Empty: true, Starts: web, Env: []string{"GATEWAY_RELAY_IDP_TOKEN_URL"}, Advanced: true},
		{Key: ClientID, Title: "Identity client ID", About: "Client ID for the OAuth client credentials grant.",
			Default: "", Empty: true, Env: []string{"GATEWAY_RELAY_IDP_CLIENT_ID"}, Advanced: true},
		{Key: ClientSecret, Title: "Identity client secret", About: "Client secret for the OAuth client credentials grant.",
			Default: "", Empty: true, Secret: true, Env: []string{"GATEWAY_RELAY_IDP_CLIENT_SECRET"}, Advanced: true},
		{Key: Scope, Title: "Identity scope", About: "Scope requested with the OAuth client credentials grant.",
			Default: "", Empty: true, Env: []string{"GATEWAY_RELAY_IDP_SCOPE"}, Advanced: true},
		{Key: Endpoint, Title: "Inbound URL", About: "Public address of this agent, recorded on the routes it owns.",
			Help:    "Leave this blank when the agent only dials out, which is enough for every message to arrive.",
			Default: "", Empty: true, Starts: web, Env: []string{"GATEWAY_RELAY_ENDPOINT"}, Advanced: true},
		{Key: Routes, Title: "Route keys", About: "Server, chat or path IDs the connector routes to this agent.",
			Help:    "Route keys take effect only together with an inbound URL.",
			Default: []string{}, Entry: &config.Entry{Noun: "key"}, Split: config.SplitCommas, Env: []string{"GATEWAY_RELAY_ROUTE_KEYS"}, Advanced: true},
		{Key: Instance, Title: "Instance ID", About: "Stable ID that ties message delivery to this agent.",
			Default: "", Empty: true, Env: []string{"GATEWAY_RELAY_INSTANCE_ID"}, Advanced: true},
		{Key: Wake, Title: "Wake URL", About: "Address the connector visits to wake this agent when messages wait.",
			Help:    "Messages that arrive while the agent sleeps stay with the connector and arrive when it reconnects.",
			Default: "", Empty: true, Starts: web, Env: []string{"GATEWAY_RELAY_WAKE_URL"}, Advanced: true},
		{Key: ReplyInThread, Title: "Slack reply threads", About: "Answer each top-level Slack message in a thread under it.",
			Help:    "Turn this off to answer Slack direct messages in place, as one rolling session.",
			Default: true, Env: []string{"GATEWAY_RELAY_SLACK_REPLY_IN_THREAD"}},
		{Key: ThreadSessions, Title: "Slack thread sessions", About: "Start a separate session for each top-level Slack message.",
			Help:    "Turn this off to keep threaded replies while every message in a direct chat shares one session.",
			Default: true, Env: []string{"GATEWAY_RELAY_SLACK_DM_THREAD_SESSIONS"}, Advanced: true},
		{Key: UnfurlLinks, Title: "Slack link previews", About: "Whether Slack shows previews of links in replies.",
			Help:    "Showing previews sends each linked reply as a new message, since Slack builds previews only when a message is posted.",
			Default: PreviewDefault, Options: previews, Env: []string{"GATEWAY_RELAY_SLACK_UNFURL_LINKS"}, Advanced: true},
		{Key: UnfurlMedia, Title: "Slack media previews", About: "Whether Slack shows previews of images and videos in replies.",
			Default: PreviewDefault, Options: previews, Env: []string{"GATEWAY_RELAY_SLACK_UNFURL_MEDIA"}, Advanced: true},
		{Key: RichBlocks, Title: "Rich block apps", About: "Fronted apps whose replies use rich block layouts.",
			Help:    "Only apps whose connector reports block formatting receive the hint.",
			Default: []string{}, Entry: &config.Entry{Noun: "app"}, Split: config.SplitCommas, Env: []string{"GATEWAY_RELAY_RICH_BLOCKS"},
			Advanced: true},
		{Key: MarkdownBlocks, Title: "Markdown block apps", About: "Fronted apps whose replies render Markdown as native blocks.",
			Help:    "Only apps whose connector reports block formatting receive the hint.",
			Default: []string{}, Entry: &config.Entry{Noun: "app"}, Split: config.SplitCommas, Env: []string{"GATEWAY_RELAY_MARKDOWN_BLOCKS"},
			Advanced: true},
	}
	settings = append(settings, gatewayconfig.Common(Name, "the relay connector",
		gatewayconfig.Has{Reactions: true, ReactionsOn: true, Quotes: true, Tasks: true})...)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Connector",
		About:    "Chat apps a relay connector carries for this agent",
		Order:    290,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
