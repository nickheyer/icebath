package config

// Profile settings for Microsoft Teams meeting summaries.
// Graph app credentials, webhook URL, and subscription settings live under Microsoft Graph.
const (
	Key = "teams_pipeline"
	// Enable automatic Teams meeting summarization.
	Enabled = Key + ".enabled"
	// Microsoft Graph meeting resources to subscribe to.
	Resources = Key + ".resources"
	// Transcript retrieval, recording fallback, and retry behavior.
	TranscriptRequired = Key + ".transcript_required"
	RecordingFallback  = Key + ".recording_fallback"
	TranscriptMinChars = Key + ".transcript_min_chars"
	TranscriptWait     = Key + ".transcript_wait"
	Retries            = Key + ".retries"
	// Scheduled-job delivery destinations for summaries.
	Deliver = Key + ".deliver"
	// How summaries are posted to Teams (auto, incoming_webhook, or graph) and the incoming webhook URL.
	TeamsMode    = Key + ".teams_mode"
	TeamsWebhook = Key + ".teams_webhook"
	// User-delegated Microsoft Graph token and target chat or team channel.
	GraphToken   = Key + ".graph_token"
	TeamsChat    = Key + ".teams_chat"
	TeamsTeam    = Key + ".teams_team"
	TeamsChannel = Key + ".teams_channel"
	// Notion database ID and property mappings for summary pages.
	NotionDatabase = Key + ".notion_database"
	NotionTitle    = Key + ".notion_title"
	NotionSummary  = Key + ".notion_summary"
	NotionMeeting  = Key + ".notion_meeting"
	// Linear team ID for creating summary issues.
	LinearTeam = Key + ".linear_team"
	// Maximum number of finished jobs to retain.
	Keep = Key + ".keep"
)

// Microsoft Graph subscription resource paths for Teams meetings.
const (
	Transcripts = "communications/onlineMeetings/getAllTranscripts"
	Recordings  = "communications/onlineMeetings/getAllRecordings"
	CallRecords = "communications/callRecords"
)

// Teams posting modes: auto picks the webhook when its URL is set, else Graph when a chat or team channel is set.
const (
	ModeAuto    = "auto"
	ModeWebhook = "incoming_webhook"
	ModeGraph   = "graph"
)

// Environment/secret variable names for Notion and Linear sinks.
const (
	NotionKey = "NOTION_API_KEY"
	LinearKey = "LINEAR_API_KEY"
)
