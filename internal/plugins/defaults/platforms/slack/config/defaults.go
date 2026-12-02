package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Slack has: channels with threads, names people call the bot by, and other bots
var Shape = access.Shape{Env: "SLACK", Groups: true, Mentions: true, Bots: true,
	ID: "a member id, which Copy member ID in a profile gives, or an email address"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: BotToken, Title: "Bot token", About: "The token of your app's bot user, which starts with xoxb.",
			Help: "It is on the OAuth and Permissions page of your app at api.slack.com/apps, once the app is installed to your workspace. " +
				"For several workspaces, give the token of each with commas between.",
			Default: "", Secret: true, Starts: []string{"xoxb-"}, Env: []string{"SLACK_BOT_TOKEN"}},
		{Key: AppToken, Title: "App token", About: "The token of the app itself, which starts with xapp.",
			Help: "Turn on Socket Mode for your app and make an app level token with the connections write scope.", Default: "",
			Secret: true, Starts: []string{"xapp-"}, Env: []string{"SLACK_APP_TOKEN"}},
	}
	// What Slack's people see of the work on a reply by default: some of it, as the assistant status of a thread shows the tools at work
	// and the words it shows while the agent thinks, without lines of tool progress, notices that a long reply still runs, the detail of
	// what runs in the answer to a message sent meanwhile, or replies shown live
	settings = append(settings, gatewayconfig.Common(Name, "Slack", gatewayconfig.Has{Reactions: true, ReactionsOn: true, Threads: true,
		Private: true, Tasks: true, Words: true, Tier: gatewayconfig.TierMedium,
		Display: map[string]any{gatewayconfig.LeafProgress: gatewayconfig.ProgressOff, gatewayconfig.LeafLongRunning: gatewayconfig.LongOff,
			gatewayconfig.LeafBusyDetail: false, gatewayconfig.LeafStreaming: false}})...)
	settings = append(settings,
		config.Setting{Key: DirectThreads, Title: "Threads in direct chats",
			About:   "Answer a message written outside a thread of a direct chat in a new thread under it.",
			Help:    "Each talk then has a thread and a session of its own. Turned off, a direct chat is one long talk answered where people write.",
			Default: true, Env: []string{"SLACK_DM_TOP_LEVEL_THREADS_AS_SESSIONS"}},
		config.Setting{Key: ThreadTitles, Title: "Thread names", About: "Name a thread of a direct chat after the talk held in it.",
			Help: "Slack lists the threads of an app that is an agent by these names. A thread is named after its first message, then after " +
				"the title of its session.", Default: true, Env: []string{"SLACK_ASSISTANT_THREAD_TITLES"}, Advanced: true},
		config.Setting{Key: Broadcast, Title: "Replies in the channel", About: "Show what the app posts in a thread in the channel as well.",
			Help: "Slack then shows it under the thread and in the channel, as Also send to channel does.", Default: false,
			Env: []string{"SLACK_REPLY_BROADCAST"}},
		config.Setting{Key: LinkPreviews, Title: "Link previews",
			About: "Show a preview of the pages that the links in what the app posts lead to.",
			Help:  "Slack shows the page under the message, as it does for links that people post.", Default: false,
			Env: []string{"SLACK_UNFURL_LINKS"}},
		config.Setting{Key: MediaPreviews, Title: "Media previews",
			About: "Show the images and videos that the links in what the app posts lead to.",
			Help:  "Turned off, a link to an image or a video shows as a link alone.", Default: true, Env: []string{"SLACK_UNFURL_MEDIA"}},
		config.Setting{Key: Layout, Title: "Reply layout", About: "How a reply of the agent is laid out in Slack.",
			Help: "Blocks shows headings, lists, quotes and tables the way Slack draws them. Markdown leaves the layout to Slack. Text shows " +
				"a table as plain text.", Default: LayoutText, Env: []string{"SLACK_REPLY_LAYOUT"}, Options: config.Options(
				config.Option{Value: LayoutText, Title: "Text", About: "Slack's own marks, which show a table as plain text"},
				config.Option{Value: LayoutMarkdown, Title: "Markdown", About: "Markdown that Slack lays out itself"},
				config.Option{Value: LayoutBlocks, Title: "Blocks", About: "Headings, lists, quotes and real tables laid out by icebath"},
			)},
		config.Setting{Key: Feedback, Title: "Feedback buttons",
			About: "Show a thumb up and a thumb down under each reply laid out as blocks or Markdown.",
			Help:  "A press reaches the agent as that emoji on the reply. It needs Reply layout set to Markdown or Blocks.", Default: false,
			Env: []string{"SLACK_FEEDBACK_BUTTONS"}, Advanced: true},
		config.Setting{Key: Prompts, Title: "Suggested prompts",
			About: "Prompts that Slack offers a person who opens a new talk with the app.",
			Help: "Slack shows at most four, in direct chats with an app that is an agent of Slack. A press sends the message of the " +
				"prompt.", Default: []any{}, Advanced: true, Entry: &config.Entry{Noun: "prompt", Fields: []config.Setting{
				{Key: PromptTitle, Title: "Title", About: "What the button of the prompt says.", Help: "At most 75 characters show.",
					Default: "", Need: true},
				{Key: PromptMessage, Title: "Message", About: "What a press of the prompt sends.", Default: "", Need: true},
			}}},
		config.Setting{Key: PromptsTitle, Title: "Prompts heading", About: "The line Slack shows above the suggested prompts.",
			Help: "Such as Try one of these. Without one Slack shows a heading of its own.", Default: "", Zero: "Slack's own",
			Advanced: true},
		config.Setting{Key: IgnoreOthers, Title: "Messages to others",
			About:   "Leave a message that opens by calling another person to that person.",
			Help:    "Such a message is left alone even in a channel where the app answers everything, unless it names the app too.",
			Default: false, Env: []string{"SLACK_IGNORE_OTHER_USER_MENTIONS"}, Advanced: true},
		config.Setting{Key: APIPeople, Title: "API posters",
			About: "People whose messages posted through the API of Slack count as their own.",
			Help: "Each is a member id. Otherwise a message that an app posts for a person, without the id Slack gives what people type, " +
				"counts as a bot's.", Default: []string{}, Entry: &config.Entry{Noun: "person"}, Env: []string{"SLACK_API_HUMAN_USERS"},
			Advanced: true},
		config.Setting{Key: Triggers, Title: "Reaction triggers", About: "Emoji that hand the message they are set on to the agent.",
			Help:    "Write the name of each, such as eyes, or all for every emoji. With all, only reactions on the app's own messages count.",
			Default: []string{}, Entry: &config.Entry{Noun: "emoji"}, Env: []string{"SLACK_REACTION_TRIGGERS"}, Advanced: true},
		config.Setting{Key: TriggerTarget, Title: "Reaction target", About: "The channel that a message a reaction hands over goes to.",
			Help: "A channel id, with a colon and a thread after it to go into that thread. Without one, it goes into the thread of the " +
				"message.", Default: "", Zero: "Same thread", Env: []string{"SLACK_REACTION_TRIGGER_TARGET"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Slack",
		About:    "An app of yours in a Slack workspace",
		Order:    30,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
