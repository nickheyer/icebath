package config

import (
	"time"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// Settings of who may write to a profile's chat apps that every app shares
const (
	Key = gatewayconfig.Key + ".access"
	// People every chat app lets in, each by an id, a handle, a phone number or an email address of theirs on any app
	AllowedUsers = Key + ".allowed_users"
	// Anyone may write to every chat app
	AllowAll = Key + ".allow_all_users"
	// People no chat app answers, whatever else lets them in
	BlockedUsers = Key + ".blocked_users"
	// What someone not let in gets for writing directly: Pair, Ignore or Decline
	Strangers = Key + ".unauthorized_dm_behavior"
	// What a stranger who is declined is told, the usual words when it holds none
	DeclineMessage = Key + ".unauthorized_dm_decline_message"
	// The person is told in icebath when a stranger writes
	Notify = Key + ".notify_strangers"
	// People who may approve, deny and revoke others from a direct chat of a chat app, each the name of an app, a colon and an id there
	Admins = Key + ".admins"
	// How long a pairing code is good for
	CodeLifetime = Key + ".pairing_code_lifetime"
	// Least time between two pairing codes of one sender
	CodeInterval = Key + ".pairing_interval"
	// Most pairing codes of one app that wait at a time
	MaxPending = Key + ".pairing_max_pending"
	// Wrong codes typed in a row before no code is taken for a while, and how long that while is
	MaxFailures = Key + ".pairing_max_failures"
	Lockout     = Key + ".pairing_lockout"
	// Bots that keep answering each other in one chat are left unanswered for a while
	BotLoopGuard = Key + ".bot_loop_guard"
	// Messages of bots one chat may bring within the window before the guard trips, and how long the chat is then left alone
	BotLoopEvents   = Key + ".bot_loop_max_events"
	BotLoopWindow   = Key + ".bot_loop_window"
	BotLoopCooldown = Key + ".bot_loop_cooldown"
)

// Names of the settings of who may write to one chat app, each kept under the app's own section
const (
	// People the app lets in, a star for everyone
	AllowFrom = "allow_from"
	// Anyone may write to the app
	AllowEveryone = "allow_all_users"
	// People the app never answers
	BlockFrom = "block_from"
	// Who may write in direct chats: Auto, Pairing, Allowlist, Open or Disabled
	DirectPolicy = "dm_policy"
	// What a stranger gets on this app, the shared choice when it holds none
	AppStrangers = "unauthorized_dm_behavior"
	// Who may write in chats of several people: Allowlist, Open or Disabled
	GroupPolicy = "group_policy"
	// People let in in chats of several people besides those let in everywhere
	GroupAllowFrom = "group_allow_from"
	// Chats of several people where everyone may write
	OpenChats = "group_allowed_chats"
	// The only chats of several people answered in, every chat when it holds none
	AllowedChats = "allowed_chats"
	// Chats never read
	IgnoredChats = "ignored_chats"
	// The only topics answered in and the topics never read, each a topic or a chat and a topic with a colon between
	AllowedTopics = "allowed_topics"
	IgnoredTopics = "ignored_topics"
	// Rules of single chats, by the id of each
	ChatRules = "chats"
	// Messages in chats of several people are answered only when they name the bot
	RequireMention = "require_mention"
	// Chats and topics answered without being named, and chats that always need it
	FreeChats    = "free_response_chats"
	FreeTopics   = "free_response_topics"
	MentionChats = "require_mention_chats"
	// A thread the bot already takes part in still needs the bot named
	ThreadMention = "thread_require_mention"
	// Patterns of text that count as naming the bot
	MentionWords = "mention_patterns"
	// A message that names the bot is answered in chats outside the allowed ones too
	Guests = "guest_mode"
	// A message that names other bots and not this one is left to them
	ExclusiveMentions = "exclusive_bot_mentions"
	// Which messages of other bots are answered: None, Mentions or All
	AllowBots = "allow_bots"
	// Roles whose holders are let in
	AllowedRoles = "allowed_roles"
	// People who may run every command in direct chats and in chats of several people, and the commands everyone else may run there
	// besides /help and /whoami. While a list of people names nobody, everyone let in may run every command there
	CommandAdmins      = "allow_admin_from"
	UserCommands       = "user_allowed_commands"
	GroupCommandAdmins = "group_allow_admin_from"
	GroupUserCommands  = "group_user_allowed_commands"
)

// Fields of the rules of one chat
const (
	// Who may write in the chat: the app's own settings when it holds none, else Open, Allowlist, Disabled or Approvers
	RulePolicy = "policy"
	// People let in in the chat besides those let in everywhere
	RuleAllowFrom = "allow_from"
	// People the bot never answers in the chat
	RuleBlockFrom = "block_from"
	// Whether the chat needs the bot named: the app's own rule when it holds none, else Always or Never
	RuleMention = "mention"
	// What the agent is told in the chat on top of what every session is told
	RuleInstructions = "instructions"
	// Skills the sessions of the chat load
	RuleSkills = "skills"
	// The provider and the model that answer in the chat, in place of those of new sessions
	RuleProvider = "provider"
	RuleModel    = "model"
	// Whether the agent may leave a message of the chat without a reply: May or MayNot, else as the rules of every chat say
	RuleSilence = "silence"
	// RuleWritable lists the folders the chat's sessions change without asking, besides the session's folder.
	RuleWritable = "writable"
)

// Who may write in direct chats
const (
	// Strangers get a pairing code until people are listed, and are ignored once some are
	Auto = "auto"
	// Strangers get a pairing code the person approves
	Pairing = "pairing"
	// Only people listed or approved
	Allowlist = "allowlist"
	// Anyone
	Open = "open"
	// Nobody
	Disabled = "disabled"
)

// Who may write in one chat whose rule lets in the approvers of the profile alone
const Approvers = "approvers"

// What a stranger gets for writing directly
const (
	Pair    = "pair"
	Ignore  = "ignore"
	Decline = "decline"
)

// Which messages of other bots are answered
const (
	BotsNone     = "none"
	BotsMentions = "mentions"
	BotsAll      = "all"
)

// Whether one chat needs the bot named
const (
	Always = "always"
	Never  = "never"
)

// Whether the agent may leave a message of one chat without a reply
const (
	May    = "allow"
	MayNot = "deny"
	// Unnamed lets a message without the bot's name go unanswered.
	Unnamed = "unnamed"
)

// DefaultDecline is the default decline message.
const DefaultDecline = "Hi! I only answer the people I was set up for, so I can't help you here. Sorry!"

// Defaults of the settings, which the engine falls back to for a value that is no number: how long a pairing code is good for, the
// least time between two codes of one sender, the codes of one app that may wait, the wrong codes in a row before none is taken and for
// how long none is, then the messages of bots one chat may bring within the window and how long the chat is left alone once it brought
// more
const (
	DefaultLifetime     = time.Hour
	DefaultInterval     = 10 * time.Minute
	DefaultPending      = 3
	DefaultFailures     = 5
	DefaultLockout      = time.Hour
	DefaultLoopEvents   = 20
	DefaultLoopWindow   = 5 * time.Minute
	DefaultLoopCooldown = 10 * time.Minute
)

// Key of a setting of who may write to one chat app, by the key of the app's section and the name of the setting
func Of(section, name string) string {
	return section + "." + name
}
