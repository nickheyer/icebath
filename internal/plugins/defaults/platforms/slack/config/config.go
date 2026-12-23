package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name identifies the Slack plugin as a session source.
const Name = "slack"

// Settings keys for each profile's Slack app.
const (
	Key = gatewayconfig.Key + "." + Name
	// BotToken stores Slack bot user OAuth tokens (xoxb-), one per workspace.
	BotToken = Key + ".bot_token"
	// AppToken stores the app-level Socket Mode token (xapp-).
	AppToken = Key + ".app_token"
	// IgnoreOthers ignores channel messages addressed to another user first.
	IgnoreOthers = Key + ".ignore_other_user_mentions"
	// FollowupSilence lets the agent stay silent on a channel thread reply that does not mention the app.
	FollowupSilence = Key + ".thread_followup_silence"
	// APIPeople lists Slack user IDs treated as human senders even when posting via the API.
	APIPeople = Key + ".api_human_users"
	// Triggers lists emoji reactions that dispatch a message to the agent, routed to TriggerTarget.
	Triggers      = Key + ".reaction_triggers"
	TriggerTarget = Key + ".reaction_trigger_target"
	// DirectThreads treats each top-level DM thread as a separate session.
	DirectThreads = Key + ".dm_top_level_threads_as_sessions"
	// ThreadTitles automatically titles DM threads from the session topic.
	ThreadTitles = Key + ".assistant_thread_titles"
	// Broadcast also posts thread replies back to the parent channel.
	Broadcast = Key + ".reply_broadcast"
	// LinkPreviews and MediaPreviews control Slack link and media unfurling on outgoing replies.
	LinkPreviews  = Key + ".unfurl_links"
	MediaPreviews = Key + ".unfurl_media"
	// Layout selects how outgoing replies are formatted (mrkdwn, markdown, or blocks).
	Layout = Key + ".reply_layout"
	// Feedback adds thumbs-up/down buttons under block or Markdown replies.
	Feedback = Key + ".feedback_buttons"
	// Prompts and PromptsTitle configure suggested prompts shown in new Slack threads.
	Prompts      = Key + ".suggested_prompts"
	PromptsTitle = Key + ".suggested_prompts_title"
	// Commands left out of the app manifest's native slash commands and reached as /icebath <command>.
	ViaIcebath = Key + ".slash_via_icebath"
)

// Reply layout modes.
const (
	LayoutText     = "text"
	LayoutMarkdown = "markdown"
	LayoutBlocks   = "blocks"
)

// Prompt defines a suggested prompt button label and submitted message text.
const (
	PromptTitle   = "title"
	PromptMessage = "message"
)
