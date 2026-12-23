package access

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// Settings returns access control settings for a chat app section, tailored to its Shape.
// When Shape provides an env var prefix, each setting binds to a corresponding prefix-based variable that is kept private to icebath.
func Settings(section string, shape Shape) []config.Setting {
	settings := shaped(section, shape)
	// Prefix-based env vars cannot be enumerated statically; each setting documents its own variable name.
	for i := range settings {
		if len(settings[i].Env) > 0 {
			settings[i].Private = true
		}
	}
	return settings
}

// shaped builds the ordered access settings for a chat app, attaching any prefix-derived env var names.
func shaped(section string, shape Shape) []config.Setting {
	key := func(name string) string { return accessconfig.Of(section, name) }
	env := func(name string) []string {
		if shape.Env == "" {
			return nil
		}
		return []string{shape.Env + "_" + name}
	}
	id := "Enter user IDs from this app."
	if shape.ID != "" {
		id = "Each is " + shape.ID + "."
	}
	person, chat := &config.Entry{Noun: "person"}, &config.Entry{Noun: "chat"}
	blocked := config.Setting{Key: key(accessconfig.BlockFrom), Title: "Blocked users",
		About: "Users blocked on this app, regardless of other access rules.", Help: id, Default: []string{}, Entry: person,
		Split: config.SplitCommas, Env: env("BLOCKED_USERS"), Advanced: true}
	bots := config.Setting{Key: key(accessconfig.AllowBots), Title: "Other bots", About: "Which bot messages to answer.",
		Default: accessconfig.BotsNone, Env: env("ALLOW_BOTS"), Options: config.Options(
			config.Option{Value: accessconfig.BotsNone, Title: "None", About: "Ignore messages from other bots"},
			config.Option{Value: accessconfig.BotsMentions, Title: "Mentions", About: "Only messages that mention the bot"},
			config.Option{Value: accessconfig.BotsAll, Title: "All", About: "All messages from other bots"},
		)}
	// An app whose messages carry no bot flag names its peer bots, so the bot and loop rules engage for them.
	peers := config.Setting{Key: key(accessconfig.BotUsers), Title: "Bot users", About: "Senders on this app that are other bots.",
		Help:    fit(id, "Their messages follow the Other bots setting and loop protection, like any bot."),
		Default: []string{}, Entry: person, Split: config.SplitCommas, Env: env("BOT_USERS"), Advanced: true}
	chats := config.Setting{Key: key(accessconfig.ChatRules), Title: "Chat rules",
		About:   "Settings for individual chats, keyed by chat ID.",
		Help:    "Use * for all chats or chat:topic for a specific topic.",
		Default: map[string]any{}, Advanced: true, Entry: &config.Entry{Noun: "chat", Name: "Chat", Fields: rules(shape, id)}}
	// Apps that enforce their own access control omit allowlists and configure only blocks and ignored senders.
	if shape.Trusted {
		settings := append(append([]config.Setting{blocked}, where(key, env, shape, id)...), chats)
		if !shape.Bots {
			settings = append(settings, peers)
		}
		settings = append(settings, bots)
		return append(settings, commanding(key, env, shape, id)...)
	}
	settings := []config.Setting{
		{Key: key(accessconfig.AllowFrom), Title: "Allowed users", About: "Users allowed to message the bot on this app.",
			Help: fit(id, "Use * to allow everyone.", "Users approved through /pairing also have access."), Default: []string{},
			Split: config.SplitCommas, Entry: person, Env: env("ALLOWED_USERS")},
		{Key: key(accessconfig.AllowEveryone), Title: "Allow everyone", About: "Allow anyone to message the bot on this app.", Default: false,
			Env: env("ALLOW_ALL_USERS")},
		{Key: key(accessconfig.DirectPolicy), Title: "Direct chats", About: "Who can send the bot direct messages.",
			Default: accessconfig.Auto, Env: env("DM_POLICY"), Options: config.Options(
				config.Option{Value: accessconfig.Auto, Title: "Automatic", About: "Offer pairing codes until an allowlist is set"},
				config.Option{Value: accessconfig.Pairing, Title: "Pairing", About: "Give unknown users a pairing code for approval"},
				config.Option{Value: accessconfig.Allowlist, Title: "Allowed users", About: "Only listed or approved users"},
				config.Option{Value: accessconfig.Open, Title: "Anyone", About: "Answer all users"},
				config.Option{Value: accessconfig.Disabled, Title: "Nobody", About: "Ignore all direct messages"},
			)},
		{Key: key(accessconfig.AppStrangers), Title: "Unknown users", About: "How to respond to direct messages from unknown users.",
			Help: "Overrides the shared chat setting. Leave empty to use the shared setting.", Default: shape.Strangers,
			Empty: true, Env: env("UNAUTHORIZED_DM_BEHAVIOR"), Advanced: true, Options: config.Options(
				config.Option{Value: accessconfig.Pair, Title: "Pairing code", About: "Send a code for approval in icebath"},
				config.Option{Value: accessconfig.Ignore, Title: "Ignore", About: "Ignore the message"},
				config.Option{Value: accessconfig.Decline, Title: "Decline", About: "Send the decline message once a day"},
			)},
		blocked,
	}
	if shape.Groups {
		settings = append(settings,
			config.Setting{Key: key(accessconfig.GroupPolicy), Title: "Group chats",
				About:   "Who can message the bot in group chats.",
				Default: accessconfig.Allowlist, Env: env("GROUP_POLICY"), Options: config.Options(
					config.Option{Value: accessconfig.Allowlist, Title: "Allowed users", About: "Allowed users and anyone in an open chat"},
					config.Option{Value: accessconfig.Open, Title: "Anyone", About: "Anyone in a group with the bot"},
					config.Option{Value: accessconfig.Disabled, Title: "Nobody", About: "Ignore all group messages"},
				)},
			config.Setting{Key: key(accessconfig.GroupAllowFrom), Title: "Group users",
				About: "Additional users allowed to message the bot in groups.", Help: id, Default: []string{},
				Split: config.SplitCommas, Entry: person, Env: env("GROUP_ALLOWED_USERS")},
			config.Setting{Key: key(accessconfig.OpenChats), Title: "Open chats",
				About: "Group chats where anyone can message the bot.",
				Help:  "Enter chat IDs or names. Use * for all chats.", Default: []string{}, Entry: chat,
				Split: config.SplitCommas, Env: env("GROUP_ALLOWED_CHATS")},
		)
	}
	settings = append(append(settings, where(key, env, shape, id)...), chats)
	if !shape.Bots {
		settings = append(settings, peers)
	}
	settings = append(settings, bots)
	if shape.Roles {
		settings = append(settings, config.Setting{Key: key(accessconfig.AllowedRoles), Title: "Allowed roles",
			About: "Server roles that grant access to the bot.", Help: "Enter role IDs or names.", Default: []string{},
			Split: config.SplitCommas, Entry: &config.Entry{Noun: "role"}, Env: env("ALLOWED_ROLES")})
	}
	return append(settings, commanding(key, env, shape, id)...)
}

// helpLimit is the maximum length for a setting help string.
const helpLimit = 200

// helpText joins sentences up to helpLimit, always keeping the first sentence so app-specific details truncate gracefully.
func fit(sentences ...string) string {
	text := sentences[0]
	for _, sentence := range sentences[1:] {
		if len(text)+1+len(sentence) > helpLimit {
			break
		}
		text += " " + sentence
	}
	return text
}

// groupSettings returns settings controlling where and how the app responds in group chats.
func where(key func(name string) string, env func(name string) []string, shape Shape, id string) []config.Setting {
	if !shape.Groups {
		return nil
	}
	chat, topic := &config.Entry{Noun: "chat"}, &config.Entry{Noun: "topic"}
	settings := []config.Setting{
		{Key: key(accessconfig.AllowedChats), Title: "Allowed chats", About: "Restrict group replies to these chats.",
			Help: "Enter chat IDs or names. This does not affect direct messages.", Default: []string{},
			Empty: true, Split: config.SplitCommas, Entry: chat, Env: env("ALLOWED_CHATS")},
		{Key: key(accessconfig.IgnoredChats), Title: "Ignored chats", About: "Chats where the bot stays silent.",
			Help: "Enter chat IDs or names.", Default: []string{}, Split: config.SplitCommas, Entry: chat, Env: env("IGNORED_CHATS")},
		{Key: key(accessconfig.AllowedTopics), Title: "Allowed topics", About: "Restrict replies to these topics or threads.",
			Help: "Enter topic IDs or chat:topic pairs, such as -100123:7.", Default: []string{},
			Empty: true, Split: config.SplitCommas, Entry: topic, Env: env("ALLOWED_TOPICS"), Advanced: true},
		{Key: key(accessconfig.IgnoredTopics), Title: "Ignored topics", About: "Topics or threads the bot ignores.",
			Help: "Enter topic IDs or chat:topic pairs, such as -100123:7.", Default: []string{},
			Split: config.SplitCommas, Entry: topic, Env: env("IGNORED_TOPICS"), Advanced: true},
	}
	if !shape.Mentions {
		return settings
	}
	return append(settings,
		config.Setting{Key: key(accessconfig.RequireMention), Title: "Require mention",
			About: "Only answer group messages that mention the bot.",
			Help:  "Replies to the bot also count as mentions.", Default: true, Env: env("REQUIRE_MENTION")},
		config.Setting{Key: key(accessconfig.FreeChats), Title: "Mention-free chats",
			About: "Group chats where replies do not require a mention.",
			Help:  "Enter chat IDs or names. Use * to remove the mention requirement in all chats.", Default: []string{}, Entry: chat,
			Split: config.SplitCommas, Env: env("FREE_RESPONSE_CHATS")},
		config.Setting{Key: key(accessconfig.FreeTopics), Title: "Mention-free topics",
			About: "Topics or threads where replies do not require a mention.",
			Help:  "Enter topic IDs or chat:topic pairs, such as -100123:7.", Default: []string{},
			Split: config.SplitCommas, Entry: topic, Env: env("FREE_RESPONSE_TOPICS"), Advanced: true},
		config.Setting{Key: key(accessconfig.MentionChats), Title: "Mention-required chats",
			About: "Chats that require a mention, regardless of the default.",
			Help:  "Enter chat IDs or names.", Default: []string{}, Entry: chat, Env: env("REQUIRE_MENTION_CHATS"),
			Split: config.SplitCommas, Advanced: true},
		config.Setting{Key: key(accessconfig.ThreadMention), Title: "Thread mentions",
			About: "Require mentions even in threads where the bot is participating.", Default: false,
			Env: env("THREAD_REQUIRE_MENTION"), Advanced: true},
		config.Setting{Key: key(accessconfig.MentionWords), Title: "Mention words",
			About: "Additional words or patterns that count as mentions.",
			Help:  "Patterns match message text regardless of case. For example: hey bot.", Default: []string{},
			Split: config.SplitLines, Entry: &config.Entry{Noun: "pattern"}, Env: env("MENTION_PATTERNS"), Advanced: true},
		config.Setting{Key: key(accessconfig.VoiceMentions), Title: "Spoken mentions",
			About: "Count mention words spoken in group voice notes.",
			Help: "Voice notes from allowed members that need a mention go to speech to text to look for mention words, " +
				"when speech to text is on.", Default: false, Env: env("VOICE_MENTION_PATTERNS"), Advanced: true},
		config.Setting{Key: key(accessconfig.Guests), Title: "Guest mentions",
			About: "Answer mentions in chats outside the allowed list.", Default: false, Env: env("GUEST_MODE"),
			Advanced: true},
		config.Setting{Key: key(accessconfig.ExclusiveMentions), Title: "Other bot mentions",
			About: "Ignore messages that mention other bots but not this one.", Default: true,
			Env: env("EXCLUSIVE_BOT_MENTIONS"), Advanced: true},
	)
}

// commandSettings returns settings controlling which commands users can run in direct and group chats.
func commanding(key func(name string) string, env func(name string) []string, shape Shape, id string) []config.Setting {
	person, command := &config.Entry{Noun: "person"}, &config.Entry{Noun: "command"}
	settings := []config.Setting{
		{Key: key(accessconfig.CommandAdmins), Title: "Command admins",
			About: "Users who can run all commands in direct messages.",
			Help:  fit(id, "Leave empty to give all allowed users access to every command."), Default: []string{}, Entry: person,
			Split: config.SplitCommas, Env: env("ALLOW_ADMIN_FROM"), Advanced: true},
		{Key: key(accessconfig.UserCommands), Title: "User commands",
			About:   "Commands available to other users in direct messages.",
			Help:    "Enter command names, such as stop. /help and /whoami are always available. Leave empty to use the group command list.",
			Default: []string{}, Entry: command, Env: env("USER_ALLOWED_COMMANDS"), Advanced: true},
	}
	if !shape.Groups {
		return settings
	}
	return append(settings,
		config.Setting{Key: key(accessconfig.GroupCommandAdmins), Title: "Group command admins",
			About: "Users who can run all commands in groups.",
			Help:  fit(id, "Leave empty to give all allowed users access to every command."), Default: []string{}, Entry: person,
			Split: config.SplitCommas, Env: env("GROUP_ALLOW_ADMIN_FROM"), Advanced: true},
		config.Setting{Key: key(accessconfig.GroupUserCommands), Title: "Group user commands",
			About: "Commands available to other users in groups.",
			Help:  "Enter command names, such as stop. /help and /whoami are always available.", Default: []string{},
			Entry: command, Env: env("GROUP_USER_ALLOWED_COMMANDS"), Advanced: true},
	)
}

// ruleFields returns the config fields supported inside each per-chat rule entry.
func rules(shape Shape, id string) []config.Setting {
	fields := []config.Setting{
		{Key: accessconfig.RuleInstructions, Title: "Instructions",
			About: "Additional instructions for this chat.",
			Help:  "Describe the purpose of the chat or how the agent should respond.", Default: ""},
		{Key: accessconfig.RuleSkills, Title: "Skills", About: "Skills to load for this chat.",
			Help: "Enter skill names from /skills.", Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "skill"}},
		{Key: accessconfig.RuleWritable, Title: "Writable folders", About: "Additional folders the agent can edit without approval in this chat.",
			Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "folder"}, Path: &config.Path{Kind: config.PathFolder},
			Split: config.SplitLines},
		{Key: accessconfig.RuleProvider, Title: "Provider", About: "Model provider for this chat.",
			Help: "Leave empty to use the session's provider.", Default: "", Empty: true, Picks: providerconfig.PickProvider},
		{Key: accessconfig.RuleModel, Title: "Model", About: "Override the default model for this chat.",
			Help: "A model selected with /model stays in use until this rule changes.", Default: "", Empty: true,
			Picks: providerconfig.PickModel},
		{Key: accessconfig.RuleSilence, Title: "Optional replies", About: "When the agent can choose not to reply.",
			Help: "The agent receives this instruction. If it chooses not to reply, nothing is posted.", Default: accessconfig.Unnamed, Options: config.Options(
				config.Option{Value: accessconfig.Unnamed, Title: "Unmentioned", About: "Only messages that do not mention the bot"},
				config.Option{Value: accessconfig.May, Title: "Allowed", About: "The agent can skip any reply"},
				config.Option{Value: accessconfig.MayNot, Title: "Blocked", About: "Reply to every message the agent reads"},
			)},
	}
	if shape.Groups && !shape.Trusted {
		fields = append(fields,
			config.Setting{Key: accessconfig.RulePolicy, Title: "Access", About: "Who can message the bot in this chat.", Default: "",
				Help: "Approvers always have access. Leave empty to use the app's settings.", Empty: true, Options: config.Options(
					config.Option{Value: accessconfig.Open, Title: "Anyone"},
					config.Option{Value: accessconfig.Allowlist, Title: "Allowed users", About: "Only listed or approved users"},
					config.Option{Value: accessconfig.Approvers, Title: "Approvers", About: "Only this profile's approvers"},
					config.Option{Value: accessconfig.Disabled, Title: "Nobody", About: "Ignore this chat"},
				)},
			config.Setting{Key: accessconfig.RuleAllowFrom, Title: "Allowed users",
				About: "Additional users allowed to message the bot in this chat.", Help: id, Default: []string{},
				Split: config.SplitCommas, Entry: &config.Entry{Noun: "person"}},
		)
	}
	if shape.Groups {
		fields = append(fields, config.Setting{Key: accessconfig.RuleBlockFrom, Title: "Blocked users",
			About: "Users blocked in this chat, regardless of other access rules.", Help: id, Default: []string{},
			Split: config.SplitCommas, Entry: &config.Entry{Noun: "person"}})
	}
	if shape.Groups && shape.Mentions {
		fields = append(fields, config.Setting{Key: accessconfig.RuleMention, Title: "Mention",
			About: "Whether replies in this chat require a mention.",
			Help:  "Leave empty to use the app's settings.", Default: "", Empty: true, Options: config.Options(
				config.Option{Value: accessconfig.Always, Title: "Always", About: "Only messages that mention the bot"},
				config.Option{Value: accessconfig.Never, Title: "Never", About: "Answer every message"},
			)})
	}
	return fields
}
