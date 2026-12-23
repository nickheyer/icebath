package config

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Shape returns the Slack configuration schema.
var Shape = access.Shape{Env: "SLACK", Groups: true, Mentions: true, Bots: true,
	ID: "a member ID or email address (use Copy member ID in a profile to get the ID)"}

func Register(cfg *config.Config) {
	// What Slack's app-level, bot, app, user, refresh and session tokens look like, and its incoming webhook addresses: a workflow
	// address ends in a number and then the secret, the other kinds in the secret alone.
	cfg.Register(config.Credentials{Shapes: []config.CredentialShape{
		{Pattern: `xapp-\p{Nd}+-[A-Za-z0-9-]{10,}`}, {Pattern: `xox[baprs]-[A-Za-z0-9-]{10,}`},
		{Address: `(https?://hooks\.slack(?:-gov)?\.com\.?(?::\d+)?/workflows/[A-Z0-9]+/[A-Z0-9]+/\d+/)([A-Za-z0-9]{8,})`},
		{Address: `(https?://hooks\.slack(?:-gov)?\.com\.?(?::\d+)?/(?:services|workflows|triggers)/[A-Z0-9]+/[A-Z0-9]+/)(?!\d+/)([A-Za-z0-9]{8,})`},
	}})
	settings := []config.Setting{
		{Key: BotToken, Title: "Bot token", About: "Bot token, starting with xoxb.",
			Help:    "Install your app, then copy its token from OAuth and Permissions at api.slack.com/apps. Separate workspace tokens with commas.",
			Default: "", Secret: true, Starts: []string{"xoxb-"}, Env: []string{"SLACK_BOT_TOKEN"}},
		{Key: AppToken, Title: "App token", About: "App token, starting with xapp.",
			Help: "Enable Socket Mode and create an app-level token with the connections:write scope.", Default: "",
			Secret: true, Starts: []string{"xapp-"}, Env: []string{"SLACK_APP_TOKEN"}},
	}
	// Show partial tool/thinking status in Slack threads by default without verbose progress lines.
	settings = append(settings, gatewayconfig.Common(Name, "Slack", gatewayconfig.Has{Reactions: true, ReactionsOn: true, Threads: true,
		Private: true, Tasks: true, Words: true, Tier: gatewayconfig.TierMedium,
		Display: map[string]any{gatewayconfig.LeafProgress: gatewayconfig.ProgressOff, gatewayconfig.LeafLongRunning: gatewayconfig.LongOff,
			gatewayconfig.LeafBusyDetail: false, gatewayconfig.LeafStreaming: false}})...)
	settings = append(settings,
		config.Setting{Key: DirectThreads, Title: "Direct message threads",
			About:   "Start a thread when replying to a new direct message.",
			Help:    "Each thread gets its own session. Disable to keep direct messages in one continuous conversation.",
			Default: true, Env: []string{"SLACK_DM_TOP_LEVEL_THREADS_AS_SESSIONS"}},
		config.Setting{Key: ThreadTitles, Title: "Thread names", About: "Name direct message threads after their sessions.",
			Help: "Slack agent apps show these names in the thread list. Threads initially use the first message, then the session title.", Default: true, Env: []string{"SLACK_ASSISTANT_THREAD_TITLES"}, Advanced: true},
		config.Setting{Key: Broadcast, Title: "Broadcast replies", About: "Also show thread replies in the channel.",
			Help: "Works like Slack's Also send to channel option.", Default: false,
			Env: []string{"SLACK_REPLY_BROADCAST"}},
		config.Setting{Key: LinkPreviews, Title: "Link previews",
			About: "Show previews of web links in replies.",
			Help:  "Previews appear below the message.", Default: false,
			Env: []string{"SLACK_UNFURL_LINKS"}},
		config.Setting{Key: MediaPreviews, Title: "Media previews",
			About: "Show previews of linked images and videos.",
			Help:  "Disable to show links without media previews.", Default: true, Env: []string{"SLACK_UNFURL_MEDIA"}},
		config.Setting{Key: Layout, Title: "Reply layout", About: "Format for Slack replies.",
			Help: "Blocks uses native Slack elements. Markdown lets Slack format the reply. Text displays tables as plain text.", Default: LayoutText, Env: []string{"SLACK_REPLY_LAYOUT"}, Options: config.Options(
				config.Option{Value: LayoutText, Title: "Text", About: "Slack formatting with plain text tables"},
				config.Option{Value: LayoutMarkdown, Title: "Markdown", About: "Markdown rendered by Slack"},
				config.Option{Value: LayoutBlocks, Title: "Blocks", About: "Native Slack headings, lists, quotes, and tables"},
			)},
		config.Setting{Key: Feedback, Title: "Feedback buttons",
			About: "Show thumbs-up and thumbs-down buttons below replies.",
			Help:  "Feedback reaches the agent as an emoji reaction. Requires Markdown or Blocks reply layout.", Default: false,
			Env: []string{"SLACK_FEEDBACK_BUTTONS"}, Advanced: true},
		config.Setting{Key: Prompts, Title: "Suggested prompts",
			About: "Suggested prompts for new chats.",
			Help:  "Slack agent apps support up to four prompts in direct messages. Selecting one sends its message.", Default: []any{}, Advanced: true, Entry: &config.Entry{Noun: "prompt", Fields: []config.Setting{
				{Key: PromptTitle, Title: "Title", About: "Prompt button label.", Help: "Maximum 75 characters.",
					Default: "", Need: true},
				{Key: PromptMessage, Title: "Message", About: "Message to send when the prompt is selected.", Default: "", Need: true},
			}}},
		config.Setting{Key: PromptsTitle, Title: "Prompts heading", About: "Heading above suggested prompts.",
			Help: "Leave empty to use Slack's default heading.", Default: "", Empty: true,
			Advanced: true},
		config.Setting{Key: ViaIcebath, Title: "Commands under /icebath",
			About:   "Commands left out of the Slack app manifest and run as /icebath followed by the name.",
			Help:    "Slack allows 50 slash commands per app. List rarely used commands here so the ones you use most get their own.",
			Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "command"}, Advanced: true},
		config.Setting{Key: IgnoreOthers, Title: "Ignore other mentions",
			About:   "Ignore messages addressed to another person.",
			Help:    "Applies even in channels that do not require a mention. Messages that also mention the app are still answered.",
			Default: false, Env: []string{"SLACK_IGNORE_OTHER_USER_MENTIONS"}, Advanced: true},
		config.Setting{Key: FollowupSilence, Title: "Quiet thread replies",
			About:   "Let the agent stay silent on channel thread replies that do not mention the app.",
			Help:    "When this is off, an unanswered thread reply shows a short note saying no reply came, since such replies are usually meant for the app.",
			Default: false, Env: []string{"SLACK_THREAD_FOLLOWUP_SILENCE"}, Advanced: true},
		config.Setting{Key: APIPeople, Title: "API users",
			About: "Treat messages these users post through the API as user messages.",
			Help:  "Enter member IDs. Other API-posted messages without a Slack client message ID count as bot messages.", Default: []string{}, Entry: &config.Entry{Noun: "person"}, Env: []string{"SLACK_API_HUMAN_USERS"},
			Advanced: true},
		config.Setting{Key: Triggers, Title: "Reaction triggers", About: "Emoji reactions that send a message to the agent.",
			Help:    "Enter emoji names or all. With all, only reactions to the app's messages trigger the agent.",
			Default: []string{}, Entry: &config.Entry{Noun: "emoji"}, Env: []string{"SLACK_REACTION_TRIGGERS"}, Advanced: true},
		config.Setting{Key: TriggerTarget, Title: "Reaction target", About: "Destination for messages triggered by reactions.",
			Help: "Enter a channel ID or channel:thread. Leave empty to use the original message's thread.", Default: "", Empty: true, Env: []string{"SLACK_REACTION_TRIGGER_TARGET"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Slack",
		About:    "Your Slack app",
		Order:    30,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
