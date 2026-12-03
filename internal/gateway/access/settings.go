package access

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// Settings every chat app's section lists for who may talk to it, keyed under the section, shaped by what the app has. Each is set by an
// environment variable too when the shape names the start of the app's variables, such as TELEGRAM_ALLOWED_USERS
func Settings(section string, shape Shape) []config.Setting {
	key := func(name string) string { return accessconfig.Of(section, name) }
	env := func(name string) []string {
		if shape.Env == "" {
			return nil
		}
		return []string{shape.Env + "_" + name}
	}
	id := "Each is an id of a person on the app."
	if shape.ID != "" {
		id = "Each is " + shape.ID + "."
	}
	person, chat := &config.Entry{Noun: "person"}, &config.Entry{Noun: "chat"}
	blocked := config.Setting{Key: key(accessconfig.BlockFrom), Title: "Blocked people",
		About: "The people the bot never answers here, whatever else lets them in.", Help: id, Default: []string{}, Entry: person,
		Split: config.SplitCommas, Env: env("BLOCKED_USERS"), Advanced: true}
	bots := config.Setting{Key: key(accessconfig.AllowBots), Title: "Other bots", About: "Which messages from other bots the bot answers.",
		Default: accessconfig.BotsNone, Env: env("ALLOW_BOTS"), Options: config.Options(
			config.Option{Value: accessconfig.BotsNone, Title: "None", About: "Messages of other bots are left alone"},
			config.Option{Value: accessconfig.BotsMentions, Title: "Mentions", About: "Only the messages that name the bot"},
			config.Option{Value: accessconfig.BotsAll, Title: "All", About: "Every message of another bot"},
		)}
	chats := config.Setting{Key: key(accessconfig.ChatRules), Title: "Chat rules",
		About:   "Rules for single chats, listed by the id of each chat.",
		Help:    "A star in place of an id is for every chat, and a chat and a topic with a colon between are for that topic alone.",
		Default: map[string]any{}, Advanced: true, Entry: &config.Entry{Noun: "chat", Name: "Chat", Fields: rules(shape, id)}}
	// An app that itself lets in only who may write lists no people to let in, only whom and where the bot does not answer
	if shape.Trusted {
		settings := append(append([]config.Setting{blocked}, where(key, env, shape, id)...), chats)
		if shape.Bots {
			settings = append(settings, bots)
		}
		return append(settings, commanding(key, env, shape, id)...)
	}
	settings := []config.Setting{
		{Key: key(accessconfig.AllowFrom), Title: "Allowed people", About: "The people who may write to the bot here.",
			Help: fit(id, "A star lets everyone in.", "People you approve in /pairing are let in as well."), Default: []string{},
			Split: config.SplitCommas, Entry: person, Env: env("ALLOWED_USERS")},
		{Key: key(accessconfig.AllowEveryone), Title: "Everyone", About: "Let anyone who reaches the bot here write to it.", Default: false,
			Env: env("ALLOW_ALL_USERS")},
		{Key: key(accessconfig.DirectPolicy), Title: "Direct chats", About: "Who may write to the bot in a chat of their own.",
			Default: accessconfig.Auto, Env: env("DM_POLICY"), Options: config.Options(
				config.Option{Value: accessconfig.Auto, Title: "Automatic", About: "Pairing codes until people are listed, then only those listed"},
				config.Option{Value: accessconfig.Pairing, Title: "Pairing", About: "Strangers get a code that you approve"},
				config.Option{Value: accessconfig.Allowlist, Title: "Allowed people", About: "Only the people listed or approved"},
				config.Option{Value: accessconfig.Open, Title: "Anyone", About: "Everyone who writes is answered"},
				config.Option{Value: accessconfig.Disabled, Title: "Nobody", About: "Direct chats are never answered"},
			)},
		{Key: key(accessconfig.AppStrangers), Title: "Strangers", About: "What someone the bot does not know gets for writing to it directly.",
			Help: "The choice made here wins over the one that every chat app shares. Empty uses that one.", Default: shape.Strangers,
			Empty: true, Env: env("UNAUTHORIZED_DM_BEHAVIOR"), Advanced: true, Options: config.Options(
				config.Option{Value: accessconfig.Pair, Title: "Pairing code", About: "A code that you approve in icebath"},
				config.Option{Value: accessconfig.Ignore, Title: "Nothing", About: "The message is left unanswered"},
				config.Option{Value: accessconfig.Decline, Title: "Decline", About: "The decline message, once a day"},
			)},
		blocked,
	}
	if shape.Groups {
		settings = append(settings,
			config.Setting{Key: key(accessconfig.GroupPolicy), Title: "Group chats",
				About:   "Who may write to the bot in chats of several people.",
				Default: accessconfig.Allowlist, Env: env("GROUP_POLICY"), Options: config.Options(
					config.Option{Value: accessconfig.Allowlist, Title: "Allowed people", About: "People let in, and anyone in an open chat"},
					config.Option{Value: accessconfig.Open, Title: "Anyone", About: "Everyone in a chat the bot is in"},
					config.Option{Value: accessconfig.Disabled, Title: "Nobody", About: "Chats of several people are never answered"},
				)},
			config.Setting{Key: key(accessconfig.GroupAllowFrom), Title: "Allowed in groups",
				About: "People who may write in chats of several people, besides those allowed everywhere.", Help: id, Default: []string{},
				Split: config.SplitCommas, Entry: person, Env: env("GROUP_ALLOWED_USERS")},
			config.Setting{Key: key(accessconfig.OpenChats), Title: "Open chats",
				About: "Chats of several people where everyone may write to the bot.",
				Help:  "Each is the id or the name of a chat. A star opens every chat.", Default: []string{}, Entry: chat,
				Split: config.SplitCommas, Env: env("GROUP_ALLOWED_CHATS")},
		)
	}
	settings = append(append(settings, where(key, env, shape, id)...), chats)
	if shape.Bots {
		settings = append(settings, bots)
	}
	if shape.Roles {
		settings = append(settings, config.Setting{Key: key(accessconfig.AllowedRoles), Title: "Allowed roles",
			About: "Roles of a server whose holders may write to the bot.", Help: "Each is the id or the name of a role.", Default: []string{},
			Split: config.SplitCommas, Entry: &config.Entry{Noun: "role"}, Env: env("ALLOWED_ROLES")})
	}
	return append(settings, commanding(key, env, shape, id)...)
}

// Longest help of a setting
const helpLimit = 200

// The sentences as one help text, the first always and each one after it only while the text stays within what a help may hold, so a long
// description of an app's ids crowds out what is said of every app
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

// Settings of where an app answers and when a message must name the bot, for an app with chats of several people: the chats and topics
// answered in and never read, the rules of single chats, and on an app where the bot can be named what frees a chat of it
func where(key func(name string) string, env func(name string) []string, shape Shape, id string) []config.Setting {
	if !shape.Groups {
		return nil
	}
	chat, topic := &config.Entry{Noun: "chat"}, &config.Entry{Noun: "topic"}
	settings := []config.Setting{
		{Key: key(accessconfig.AllowedChats), Title: "Answered chats", About: "The only chats of several people that the bot answers in.",
			Help: "Each is the id or the name of a chat. Direct chats are answered whatever this says.", Default: []string{},
			Empty: true, Split: config.SplitCommas, Entry: chat, Env: env("ALLOWED_CHATS")},
		{Key: key(accessconfig.IgnoredChats), Title: "Ignored chats", About: "Chats that the bot never reads.",
			Help: "Each is the id or the name of a chat.", Default: []string{}, Split: config.SplitCommas, Entry: chat, Env: env("IGNORED_CHATS")},
		{Key: key(accessconfig.AllowedTopics), Title: "Answered topics", About: "The only topics or threads that the bot answers in.",
			Help: "Each is the id of a topic, or a chat and a topic with a colon between, such as -100123:7.", Default: []string{},
			Empty: true, Split: config.SplitCommas, Entry: topic, Env: env("ALLOWED_TOPICS"), Advanced: true},
		{Key: key(accessconfig.IgnoredTopics), Title: "Ignored topics", About: "Topics or threads that the bot never reads.",
			Help: "Each is the id of a topic, or a chat and a topic with a colon between, such as -100123:7.", Default: []string{},
			Split: config.SplitCommas, Entry: topic, Env: env("IGNORED_TOPICS"), Advanced: true},
	}
	if !shape.Mentions {
		return settings
	}
	return append(settings,
		config.Setting{Key: key(accessconfig.RequireMention), Title: "Needs a mention",
			About: "Answer in chats of several people only when a message names the bot.",
			Help:  "A reply to a message of the bot counts as naming it.", Default: true, Env: env("REQUIRE_MENTION")},
		config.Setting{Key: key(accessconfig.FreeChats), Title: "Free chats",
			About: "Chats of several people where the bot answers without being named.",
			Help:  "Each is the id or the name of a chat. A star frees every chat.", Default: []string{}, Entry: chat,
			Split: config.SplitCommas, Env: env("FREE_RESPONSE_CHATS")},
		config.Setting{Key: key(accessconfig.FreeTopics), Title: "Free topics",
			About: "Topics or threads where the bot answers without being named.",
			Help:  "Each is the id of a topic, or a chat and a topic with a colon between, such as -100123:7.", Default: []string{},
			Split: config.SplitCommas, Entry: topic, Env: env("FREE_RESPONSE_TOPICS"), Advanced: true},
		config.Setting{Key: key(accessconfig.MentionChats), Title: "Mention chats",
			About: "Chats that always need the bot named, even when others do not.",
			Help:  "Each is the id or the name of a chat.", Default: []string{}, Entry: chat, Env: env("REQUIRE_MENTION_CHATS"),
			Split: config.SplitCommas, Advanced: true},
		config.Setting{Key: key(accessconfig.ThreadMention), Title: "Threads need a mention",
			About: "Need the bot named even in a thread that the bot already takes part in.", Default: false,
			Env: env("THREAD_REQUIRE_MENTION"), Advanced: true},
		config.Setting{Key: key(accessconfig.MentionWords), Title: "Mention words",
			About: "Words that count as naming the bot, besides the name of the bot.",
			Help:  "Each is a pattern looked for in the text of a message, in any case, such as hey bot.", Default: []string{},
			Split: config.SplitLines, Entry: &config.Entry{Noun: "pattern"}, Env: env("MENTION_PATTERNS"), Advanced: true},
		config.Setting{Key: key(accessconfig.Guests), Title: "Guest mentions",
			About: "Answer a message that names the bot in chats outside the answered ones too.", Default: false, Env: env("GUEST_MODE"),
			Advanced: true},
		config.Setting{Key: key(accessconfig.ExclusiveMentions), Title: "Other bot mentions",
			About: "Leave a message that names other bots and not this one to them.", Default: true,
			Env: env("EXCLUSIVE_BOT_MENTIONS"), Advanced: true},
	)
}

// Settings of who may run which commands, in a chat of one's own with the bot and, on an app with chats of several people, in those
func commanding(key func(name string) string, env func(name string) []string, shape Shape, id string) []config.Setting {
	person, command := &config.Entry{Noun: "person"}, &config.Entry{Noun: "command"}
	settings := []config.Setting{
		{Key: key(accessconfig.CommandAdmins), Title: "Command admins",
			About: "People who may run every command in a chat of their own with the bot.",
			Help:  fit(id, "While nobody is listed, everyone let in may run every command there."), Default: []string{}, Entry: person,
			Split: config.SplitCommas, Env: env("ALLOW_ADMIN_FROM"), Advanced: true},
		{Key: key(accessconfig.UserCommands), Title: "Commands for others",
			About: "The commands everyone else may run in a chat of their own with the bot.",
			Help: "Each is the name of a command, such as stop, and anyone may run /help and /whoami. While no command is listed, the list " +
				"for groups holds.", Default: []string{}, Entry: command, Env: env("USER_ALLOWED_COMMANDS"), Advanced: true},
	}
	if !shape.Groups {
		return settings
	}
	return append(settings,
		config.Setting{Key: key(accessconfig.GroupCommandAdmins), Title: "Group command admins",
			About: "People who may run every command in chats of several people.",
			Help:  fit(id, "While nobody is listed, everyone let in may run every command there."), Default: []string{}, Entry: person,
			Split: config.SplitCommas, Env: env("GROUP_ALLOW_ADMIN_FROM"), Advanced: true},
		config.Setting{Key: key(accessconfig.GroupUserCommands), Title: "Group commands for others",
			About: "The commands everyone else may run in chats of several people.",
			Help:  "Each is the name of a command, such as stop, and anyone may run /help and /whoami.", Default: []string{},
			Entry: command, Env: env("GROUP_USER_ALLOWED_COMMANDS"), Advanced: true},
	)
}

// Fields of the rules of one chat: what the agent is told there, the skills it loads, the model that answers and whether it may stay
// silent, and on an app with chats of several people who may write there and the people let in there, unless the app itself lets in
// only who may write, the people never answered there, and whether the chat needs the bot named, where it can be
func rules(shape Shape, id string) []config.Setting {
	fields := []config.Setting{
		{Key: accessconfig.RuleInstructions, Title: "Instructions",
			About: "What the agent is told in this chat, besides what every session is told.",
			Help:  "Such as what the chat is for, or how to answer the people in it.", Default: ""},
		{Key: accessconfig.RuleSkills, Title: "Skills", About: "Skills that the sessions of this chat load.",
			Help: "Each is the name of a skill, as /skills lists them.", Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "skill"}},
		{Key: accessconfig.RuleWritable, Title: "Writable folders", About: "Folders this chat's sessions change without asking, besides the session's folder.",
			Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "folder"}, Path: &config.Path{Kind: config.PathFolder},
			Split: config.SplitLines},
		{Key: accessconfig.RuleProvider, Title: "Provider", About: "The provider of the model that answers in this chat.",
			Help: "Empty uses the session's provider.", Default: "", Empty: true, Picks: providerconfig.PickProvider},
		{Key: accessconfig.RuleModel, Title: "Model", About: "The model that answers in this chat, in place of the one new sessions use.",
			Help: "Changing the model in the chat with /model holds until this rule changes.", Default: "", Empty: true,
			Picks: providerconfig.PickModel},
		{Key: accessconfig.RuleSilence, Title: "Staying silent", About: "Whether the agent may leave a message of this chat without a reply.",
			Help: "The agent is told that it may, and nothing is posted when it chooses to.", Default: accessconfig.Unnamed, Options: config.Options(
				config.Option{Value: accessconfig.Unnamed, Title: "Unnamed only", About: "Only messages without the bot's name"},
				config.Option{Value: accessconfig.May, Title: "Allowed", About: "Any message may go without a reply"},
				config.Option{Value: accessconfig.MayNot, Title: "Not allowed", About: "Every message the agent reads gets a reply"},
			)},
	}
	if shape.Groups && !shape.Trusted {
		fields = append(fields,
			config.Setting{Key: accessconfig.RulePolicy, Title: "Who may write", About: "Who may write to the bot in this chat.", Default: "",
				Help: "Approvers may write wherever they are. Empty uses the app's other settings.", Empty: true, Options: config.Options(
					config.Option{Value: accessconfig.Open, Title: "Anyone"},
					config.Option{Value: accessconfig.Allowlist, Title: "Allowed people", About: "Only the people the lists name or you approved"},
					config.Option{Value: accessconfig.Approvers, Title: "Approvers", About: "Only the approvers of the profile"},
					config.Option{Value: accessconfig.Disabled, Title: "Nobody", About: "This chat is never answered"},
				)},
			config.Setting{Key: accessconfig.RuleAllowFrom, Title: "Allowed people",
				About: "People who may write in this chat, besides those allowed everywhere.", Help: id, Default: []string{},
				Split: config.SplitCommas, Entry: &config.Entry{Noun: "person"}},
		)
	}
	if shape.Groups {
		fields = append(fields, config.Setting{Key: accessconfig.RuleBlockFrom, Title: "Blocked people",
			About: "People the bot never answers in this chat, whatever else lets them in.", Help: id, Default: []string{},
			Split: config.SplitCommas, Entry: &config.Entry{Noun: "person"}})
	}
	if shape.Groups && shape.Mentions {
		fields = append(fields, config.Setting{Key: accessconfig.RuleMention, Title: "Mention",
			About: "Whether a message in this chat must name the bot to be answered.",
			Help:  "Empty uses the app's other settings.", Default: "", Empty: true, Options: config.Options(
				config.Option{Value: accessconfig.Always, Title: "Always", About: "Only the messages that name the bot"},
				config.Option{Value: accessconfig.Never, Title: "Never", About: "Every message is answered"},
			)})
	}
	return fields
}
