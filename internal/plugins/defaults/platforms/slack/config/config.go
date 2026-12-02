package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "slack"

// Settings each profile has for its Slack app
const (
	Key = gatewayconfig.Key + "." + Name
	// Tokens of the app's bot user, which start with xoxb-, one for each workspace the app is installed in
	BotToken = Key + ".bot_token"
	// Token of the app itself, which starts with xapp- and opens the socket its events come through
	AppToken = Key + ".app_token"
	// A message that opens by calling another person is left to them
	IgnoreOthers = Key + ".ignore_other_user_mentions"
	// People whose messages posted through Slack's API count as theirs rather than as a bot's
	APIPeople = Key + ".api_human_users"
	// Emoji that, set on a message, hand that message to the agent, and the channel, with a thread after a colon, those go to
	Triggers      = Key + ".reaction_triggers"
	TriggerTarget = Key + ".reaction_trigger_target"
	// A message written in a direct chat outside any thread is answered in a thread under it, each thread a talk of its own
	DirectThreads = Key + ".dm_top_level_threads_as_sessions"
	// A thread of a direct chat is named after the talk in it
	ThreadTitles = Key + ".assistant_thread_titles"
	// What the app posts in a thread shows in the channel as well
	Broadcast = Key + ".reply_broadcast"
	// What the app posts shows previews of the pages its links lead to, and of the images and videos they lead to
	LinkPreviews  = Key + ".unfurl_links"
	MediaPreviews = Key + ".unfurl_media"
	// How a reply is laid out: in Slack's own marks, as Markdown Slack lays out itself, or in blocks
	Layout = Key + ".reply_layout"
	// A reply laid out in blocks or as Markdown has buttons under it for a thumb up or down, which reach the agent as that emoji
	Feedback = Key + ".feedback_buttons"
	// Prompts Slack offers a person who opens a talk with the app, and the line above them
	Prompts      = Key + ".suggested_prompts"
	PromptsTitle = Key + ".suggested_prompts_title"
)

// Ways a reply is laid out
const (
	LayoutText     = "text"
	LayoutMarkdown = "markdown"
	LayoutBlocks   = "blocks"
)

// Fields of one suggested prompt: what its button says, and the message a press of it sends
const (
	PromptTitle   = "title"
	PromptMessage = "message"
)
