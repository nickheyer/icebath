package config

import (
	"time"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Shared chat app access settings across all apps.
const (
	Key = gatewayconfig.Key + ".access"
	// AllowedUsers lists user IDs, handles, phone numbers, or emails allowed on all chat apps.
	AllowedUsers = Key + ".allowed_users"
	// AllowAll permits anyone to message all chat apps.
	AllowAll = Key + ".allow_all_users"
	// BlockedUsers lists users blocked on all chat apps regardless of other rules.
	BlockedUsers = Key + ".blocked_users"
	// Strangers configures how direct messages from unknown users are handled: Pair, Ignore, or Decline.
	Strangers = Key + ".unauthorized_dm_behavior"
	// DeclineMessage overrides the default reply sent when declining unknown users.
	DeclineMessage = Key + ".unauthorized_dm_decline_message"
	// Notify enables in-app notifications when an unknown user sends a message.
	Notify = Key + ".notify_strangers"
	// Admins lists approvers formatted as app:user_id who can manage access via direct chat.
	Admins = Key + ".admins"
	// CodeLifetime sets how long a pairing code remains valid.
	CodeLifetime = Key + ".pairing_code_lifetime"
	// CodeInterval sets the minimum cooldown between pairing codes for a single sender.
	CodeInterval = Key + ".pairing_interval"
	// MaxPending limits concurrent pending pairing codes per chat app.
	MaxPending = Key + ".pairing_max_pending"
	// MaxFailures and Lockout limit consecutive invalid pairing code attempts before locking out.
	MaxFailures = Key + ".pairing_max_failures"
	Lockout     = Key + ".pairing_lockout"
	// BotLoopGuard temporarily pauses replies when bots repeatedly trigger one another.
	BotLoopGuard = Key + ".bot_loop_guard"
	// BotLoopEvents, BotLoopWindow, and BotLoopCooldown configure bot-loop detection and pause duration.
	BotLoopEvents   = Key + ".bot_loop_max_events"
	BotLoopWindow   = Key + ".bot_loop_window"
	BotLoopCooldown = Key + ".bot_loop_cooldown"
	// BotLoopHops caps the bot messages a chat answers in a row before a person writes there again.
	BotLoopHops = Key + ".bot_loop_max_hops"
	// BotReplies answers a bot that replies to the reply this bot delivered to it, which otherwise ends the exchange.
	BotReplies = Key + ".bot_replies_expect_reply"
)

// Per-app access setting keys stored under each chat app's configuration section.
const (
	// AllowFrom lists allowed user IDs for the app, or * to allow everyone.
	AllowFrom = "allow_from"
	// AllowEveryone accepts messages from any user on the app.
	AllowEveryone = "allow_all_users"
	// BlockFrom lists users blocked on the app.
	BlockFrom = "block_from"
	// DirectPolicy sets direct message access policy: Auto, Pairing, Allowlist, Open, or Disabled.
	DirectPolicy = "dm_policy"
	// AppStrangers overrides Strangers for this app when set.
	AppStrangers = "unauthorized_dm_behavior"
	// GroupPolicy sets group chat access policy: Allowlist, Open, or Disabled.
	GroupPolicy = "group_policy"
	// GroupAllowFrom lists additional users allowed in group chats.
	GroupAllowFrom = "group_allow_from"
	// OpenChats lists group chats where any member can message the bot.
	OpenChats = "group_allowed_chats"
	// AllowedChats restricts replies to the listed group chats when non-empty.
	AllowedChats = "allowed_chats"
	// IgnoredChats lists chats where all messages are ignored.
	IgnoredChats = "ignored_chats"
	// AllowedTopics and IgnoredTopics filter topics by topic ID or chat:topic.
	AllowedTopics = "allowed_topics"
	IgnoredTopics = "ignored_topics"
	// ChatRules stores per-chat rule overrides keyed by chat ID.
	ChatRules = "chats"
	// RequireMention requires mentioning the bot before replying in group chats.
	RequireMention = "require_mention"
	// FreeChats, FreeTopics, and MentionChats override RequireMention for specific chats or topics.
	FreeChats    = "free_response_chats"
	FreeTopics   = "free_response_topics"
	MentionChats = "require_mention_chats"
	// ThreadMention requires mentions even in threads where the bot already participates.
	ThreadMention = "thread_require_mention"
	// MentionWords defines custom text patterns treated as bot mentions.
	MentionWords = "mention_patterns"
	// VoiceMentions admits a group voice note that requires a mention when a mention word is spoken in it.
	VoiceMentions = "voice_mentions"
	// Guests allows replies to mentions even in chats outside the allowlist.
	Guests = "guest_mode"
	// ExclusiveMentions ignores messages that mention other bots without mentioning this bot.
	ExclusiveMentions = "exclusive_bot_mentions"
	// AllowBots controls handling of other bots' messages: None, Mentions, or All.
	AllowBots = "allow_bots"
	// BotUsers lists senders that are other bots on an app whose messages carry no bot flag, so the bot rules apply to them.
	BotUsers = "bot_users"
	// AllowedRoles lists chat roles granted access.
	AllowedRoles = "allowed_roles"
	// CommandAdmins, UserCommands, GroupCommandAdmins, and GroupUserCommands restrict slash commands
	// beyond /help and /whoami. When an admin list is empty, all allowed users can run every command.
	CommandAdmins      = "allow_admin_from"
	UserCommands       = "user_allowed_commands"
	GroupCommandAdmins = "group_allow_admin_from"
	GroupUserCommands  = "group_user_allowed_commands"
)

// Per-chat rule fields.
const (
	// RulePolicy overrides the chat access policy: Open, Allowlist, Disabled, or Approvers.
	RulePolicy = "policy"
	// RuleAllowFrom adds allowed users for this chat.
	RuleAllowFrom = "allow_from"
	// RuleBlockFrom blocks specific users in this chat.
	RuleBlockFrom = "block_from"
	// RuleMention overrides mention requirements for this chat: Always or Never.
	RuleMention = "mention"
	// RuleInstructions appends chat-specific system instructions.
	RuleInstructions = "instructions"
	// RuleSkills specifies skills loaded for sessions in this chat.
	RuleSkills = "skills"
	// RuleProvider and RuleModel override the default provider and model for this chat.
	RuleProvider = "provider"
	RuleModel    = "model"
	// RuleSilence sets whether the agent can skip replying in this chat: May or MayNot.
	RuleSilence = "silence"
	// RuleWritable lists additional folders that sessions in this chat can modify without approval.
	RuleWritable = "writable"
)

// Direct chat access policies.
const (
	// Auto issues pairing codes until users are allowlisted, then ignores unknown users.
	Auto = "auto"
	// Pairing issues pairing codes for manual approval.
	Pairing = "pairing"
	// Allowlist allows only listed or approved users.
	Allowlist = "allowlist"
	// Open allows anyone.
	Open = "open"
	// Disabled rejects all direct messages.
	Disabled = "disabled"
)

// Approvers restricts a chat rule to profile approvers only.
const Approvers = "approvers"

// Unknown direct-message behaviors.
const (
	Pair    = "pair"
	Ignore  = "ignore"
	Decline = "decline"
)

// Bot message handling modes.
const (
	BotsNone     = "none"
	BotsMentions = "mentions"
	BotsAll      = "all"
)

// Per-chat mention requirements.
const (
	Always = "always"
	Never  = "never"
)

// Per-chat silent-reply policies.
const (
	May    = "allow"
	MayNot = "deny"
	// Unnamed skips messages that do not mention the bot.
	Unnamed = "unnamed"
)

// DefaultDecline is the default decline message.
const DefaultDecline = "Sorry, I only reply to approved users."

// Default pairing and bot-loop protection thresholds used when configured values are invalid.
const (
	DefaultLifetime     = time.Hour
	DefaultInterval     = 10 * time.Minute
	DefaultPending      = 3
	DefaultFailures     = 5
	DefaultLockout      = time.Hour
	DefaultLoopEvents   = 20
	DefaultLoopWindow   = 5 * time.Minute
	DefaultLoopCooldown = 10 * time.Minute
	DefaultLoopHops     = 4
)

// Full config key for an app-scoped access setting under section.
func Of(section, name string) string {
	return section + "." + name
}
