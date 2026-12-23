package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the chat app identifier recorded as the session source for chats a relay connector fronts.
const Name = "connector"

// Profile settings for the relay connector link.
const (
	Key = gatewayconfig.Key + "." + Name
	// Connector base URL the link dials at its /relay path.
	URL = Key + ".url"
	// Keeps chat apps this agent connects itself running when the relay URL comes from the environment, which otherwise makes the
	// connector carry every chat.
	AllowDirect = Key + ".allow_direct"
	// Ordered chat apps the connector fronts on the one link, and the shared bot account behind each.
	Platforms = Key + ".platforms"
	Bots      = Key + ".bots"
	// Other agent profiles the connector may route a chat to when it serves several from this one link; "*" allows any.
	Profiles = Key + ".profiles"
	// Per-gateway identity and secret the connector authenticates the link with.
	ID     = Key + ".gateway_id"
	Secret = Key + ".secret"
	// Identity provider the link fetches the token from that the connector introspects when it issues a secret.
	TokenURL     = Key + ".idp_token_url"
	ClientID     = Key + ".idp_client_id"
	ClientSecret = Key + ".idp_client_secret"
	Scope        = Key + ".idp_scope"
	// Values asserted to the connector when it issues a secret.
	Endpoint = Key + ".inbound_url"
	Routes   = Key + ".route_keys"
	Instance = Key + ".instance_id"
	Wake     = Key + ".wake_url"
	Display  = Key + ".display_name"
	// Slack behavior controls the connector receives as frame metadata.
	ReplyInThread  = Key + ".slack_reply_in_thread"
	ThreadSessions = Key + ".slack_thread_sessions"
	UnfurlLinks    = Key + ".slack_unfurl_links"
	UnfurlMedia    = Key + ".slack_unfurl_media"
	// Fronted chat apps whose replies carry block formatting hints.
	RichBlocks     = Key + ".rich_blocks"
	MarkdownBlocks = Key + ".markdown_blocks"
)

// Fields of a shared bot entry under Bots. Field names match without regard to case or underscores, so the connector's own spelling
// of the table (botId, waNumber) reads the same.
const (
	BotID    = "bot_id"
	Username = "username"
	Phone    = "phone"
	// Connector's name for the WhatsApp number, read when Phone is not set.
	WANumber = "wa_number"
)

// Values of the Slack preview settings.
const (
	PreviewDefault = "default"
	PreviewOn      = "on"
	PreviewOff     = "off"
)
