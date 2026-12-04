package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "discord"

// Settings each profile has for its Discord bot
const (
	Key = gatewayconfig.Key + "." + Name
	// Token of the bot, from the Bot page of its application
	Token = Key + ".token"
	// Server whose roles let people write to the bot directly, where a direct chat tells no roles of its own
	RoleServer = Key + ".dm_role_auth_guild"
	// Largest file read from a message
	MaxAttachment = Key + ".max_attachment_bytes"
	// A message that names people and not the bot is left to them
	IgnoreNoMention = Key + ".ignore_no_mention"
	// How much the agent may do in servers with its tools beside chatting, and the only actions those tools take when any are named
	ServerTools   = Key + ".server_tools"
	ServerActions = Key + ".server_actions"
	// Who a message of the bot may call: everyone of a server, the people of a role, the people it names, and the author of the message
	// it answers
	MentionEveryone = Key + ".allow_mentions.everyone"
	MentionRoles    = Key + ".allow_mentions.roles"
	MentionUsers    = Key + ".allow_mentions.users"
	MentionReplied  = Key + ".allow_mentions.replied_user"
	// The commands are offered in Discord's menu under the slash, to the people who run a server alone where the profile has it so, and
	// how that menu is brought in line with them
	SlashCommands = Key + ".slash_commands"
	HideCommands  = Key + ".hide_slash_commands"
	CommandSync   = Key + ".command_sync_policy"
)

// How the menu of commands is brought in line with the commands of the profile: the commands that differ changed one by one, every
// command written again at once, or the menu left as it is
const (
	SyncSafe = "safe"
	SyncBulk = "bulk"
	SyncOff  = "off"
)

// Settings of the checks of the bot's connection to Discord, on top of the heartbeats Discord's library keeps itself
const (
	CheckKey = Key + ".liveness"
	// How often the connection is checked, never when zero, and how many checks in a row may fail before it is opened again
	CheckEvery    = CheckKey + ".interval"
	CheckFailures = CheckKey + ".failures"
	// How long Discord may leave a heartbeat unanswered, may take to answer one, and may send nothing, before a check fails. No limit
	// when zero
	CheckAck     = CheckKey + ".ack_age"
	CheckLatency = CheckKey + ".latency"
	CheckSilence = CheckKey + ".silence"
)

// Settings of the answering of messages people sent while the bot was offline
const (
	MissedKey = Key + ".missed_messages"
	// What people sent while the bot was offline is answered once it is back
	Missed = MissedKey + ".enabled"
	// Channels read for it by their ids, a star for every channel, the answered and the free chats when none are named
	MissedChannels = MissedKey + ".channels"
	// How far back a message is still answered, how many messages are read and how many answered each time, and how often one
	// message is handed on before it is given up
	MissedWindow  = MissedKey + ".window"
	MissedRead    = MissedKey + ".limit"
	MissedReplies = MissedKey + ".max_dispatches"
	MissedTries   = MissedKey + ".max_attempts"
)

// How much the agent may do in servers with its tools: nothing, reading messages, finding members and starting threads, or managing a
// server as well
const (
	ToolsOff    = "off"
	ToolsChat   = "chat"
	ToolsManage = "manage"
)

// Settings of the voice channels the bot talks in
const (
	VoiceKey = Key + ".voice"
	// How long nothing may be said or heard in a voice channel before the bot leaves it, never when zero
	VoiceIdle = VoiceKey + ".idle"
	// How long a reply waits to be said behind one whose speech stopped coming, never given up on when zero
	VoiceWait = VoiceKey + ".wait"
	// Silence sent before the bot speaks, so the first word is not lost while the call warms up
	VoiceLead = VoiceKey + ".lead_silence"
	// How loud the bot speaks
	VoiceVolume = VoiceKey + ".speech_gain"
	// People are heard while the bot speaks, where they are otherwise heard again once it finished
	VoiceOver = VoiceKey + ".hear_while_speaking"
	// A background sound while the bot works and a short word once it starts
	VoiceEffects = VoiceKey + ".effects"
	// The background sound, the file it is read from, how loud it is and how loud while the bot speaks
	VoiceAmbient       = VoiceKey + ".ambient"
	VoiceAmbientFile   = VoiceKey + ".ambient_file"
	VoiceAmbientVolume = VoiceKey + ".ambient_gain"
	VoiceDuckVolume    = VoiceKey + ".duck_gain"
	// The short word said once the bot starts on something that takes a while, and the words it is picked from
	VoiceAck        = VoiceKey + ".acknowledge"
	VoiceAckPhrases = VoiceKey + ".acknowledgements"
)

// Acknowledgements are the phrases the bot says by default.
var Acknowledgements = []string{"Let me look into that.", "One moment.", "Checking on that now.", "Give me a sec.", "On it."}

// ServerActionNames lists every server tool action, all allowed by default.
var ServerActionNames = []string{"list_guilds", "server_info", "list_channels", "channel_info", "list_roles", "member_info", "search_members",
	"fetch_messages", "list_pins", "pin_message", "unpin_message", "delete_message", "create_thread", "add_role", "remove_role"}
