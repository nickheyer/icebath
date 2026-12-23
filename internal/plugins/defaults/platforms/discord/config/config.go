package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the platform identifier recorded in session metadata.
const Name = "discord"

// Discord bot configuration keys.
const (
	Key = gatewayconfig.Key + "." + Name
	// Bot authentication token from the Discord Developer Portal.
	Token = Key + ".token"
	// Guild ID checked for role-based DM authorization.
	RoleServer = Key + ".dm_role_auth_guild"
	// Maximum inbound attachment byte size.
	MaxAttachment = Key + ".max_attachment_bytes"
	// Ignore guild messages that mention other users without mentioning the bot.
	IgnoreNoMention = Key + ".ignore_no_mention"
	// Discord server tool access level and allowed action whitelist.
	ServerTools   = Key + ".server_tools"
	ServerActions = Key + ".server_actions"
	// Outbound mention permissions for bot replies.
	MentionEveryone = Key + ".allow_mentions.everyone"
	MentionRoles    = Key + ".allow_mentions.roles"
	MentionUsers    = Key + ".allow_mentions.users"
	MentionReplied  = Key + ".allow_mentions.replied_user"
	// Discord slash command registration, admin restriction, and sync policy.
	SlashCommands = Key + ".slash_commands"
	HideCommands  = Key + ".hide_slash_commands"
	CommandSync   = Key + ".command_sync_policy"
	// Limit approval prompt buttons to the Discord command admins.
	ApprovalAdmins = Key + ".require_admin_for_exec_approval"
	// Require another bot to type the bot's @mention inline; a reply ping alone does not address it.
	BotsInline = Key + ".bots_require_inline_mention"
	// Mention the allowed users listed by ID on approval prompts.
	ApprovalMentions = Key + ".approval_mentions"
)

// Slash command synchronization modes.
const (
	SyncSafe = "safe"
	SyncBulk = "bulk"
	SyncOff  = "off"
)

// Discord gateway connection liveness check keys.
const (
	CheckKey = Key + ".liveness"
	// Check interval (0 disables) and consecutive failure threshold before reconnecting.
	CheckEvery    = CheckKey + ".interval"
	CheckFailures = CheckKey + ".failures"
	// Heartbeat ack age, heartbeat latency, and event silence limits (0 disables each check).
	CheckAck     = CheckKey + ".ack_age"
	CheckLatency = CheckKey + ".latency"
	CheckSilence = CheckKey + ".silence"
)

// Catch-up settings for messages received while the bot was offline.
const (
	MissedKey = Key + ".missed_messages"
	// Enable catch-up processing on reconnect.
	Missed = MissedKey + ".enabled"
	// Channel IDs (or "*") to scan for missed messages; defaults to allowed/mention-free chats when empty.
	MissedChannels = MissedKey + ".channels"
	// Catch-up lookback window, scan limit, reply cap, and retry limit.
	MissedWindow  = MissedKey + ".window"
	MissedRead    = MissedKey + ".limit"
	MissedReplies = MissedKey + ".max_dispatches"
	MissedTries   = MissedKey + ".max_attempts"
)

// Discord server tool access levels.
const (
	ToolsOff    = "off"
	ToolsChat   = "chat"
	ToolsManage = "manage"
)

// Discord voice channel settings.
const (
	VoiceKey = Key + ".voice"
	// Voice channel idle disconnect timeout (0 disables).
	VoiceIdle = VoiceKey + ".idle"
	// Maximum wait for a stalled speech stream before advancing (0 disables).
	VoiceWait = VoiceKey + ".wait"
	// Leading silence prepended before speech playback to avoid clipping the first word.
	VoiceLead = VoiceKey + ".lead_silence"
	// Bot TTS playback gain.
	VoiceVolume = VoiceKey + ".speech_gain"
	// Continue listening to incoming user audio while the bot is speaking.
	VoiceOver = VoiceKey + ".hear_while_speaking"
	// Enable voice effects (background audio and spoken acknowledgments).
	VoiceEffects = VoiceKey + ".effects"
	// Ambient background audio toggle, file path, gain, and ducked gain while speaking.
	VoiceAmbient       = VoiceKey + ".ambient"
	VoiceAmbientFile   = VoiceKey + ".ambient_file"
	VoiceAmbientVolume = VoiceKey + ".ambient_gain"
	VoiceDuckVolume    = VoiceKey + ".duck_gain"
	// Spoken acknowledgment toggle and default phrase list.
	VoiceAck        = VoiceKey + ".acknowledge"
	VoiceAckPhrases = VoiceKey + ".acknowledgements"
)

// Acknowledgements lists the default spoken acknowledgment phrases.
var Acknowledgements = []string{"Let me look into that.", "One moment.", "Checking on that now.", "Give me a sec.", "On it."}

// ServerActionNames lists every server tool action, all allowed by default.
var ServerActionNames = []string{"list_guilds", "server_info", "list_channels", "channel_info", "list_roles", "member_info", "search_members",
	"fetch_messages", "list_pins", "pin_message", "unpin_message", "delete_message", "create_thread", "add_role", "remove_role"}
