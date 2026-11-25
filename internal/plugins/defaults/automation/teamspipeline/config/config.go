package config

// Settings each profile has for the summaries of its Microsoft Teams meetings; the app registration Graph is reached with, the address
// Microsoft posts to and the subscriptions' upkeep are the settings of Microsoft Graph, one for every feature of the profile
const (
	Key = "teams_pipeline"
	// Meetings are summarized as Microsoft tells of their transcripts
	Enabled = Key + ".enabled"
	// What of the meetings Microsoft tells of
	Resources = Key + ".resources"
	// When a transcript is wanted: whether one is required, whether a recording stands in for none, how short counts as none, how long
	// to wait for one, and how many tries a job gets
	TranscriptRequired = Key + ".transcript_required"
	RecordingFallback  = Key + ".recording_fallback"
	TranscriptMinChars = Key + ".transcript_min_chars"
	TranscriptWait     = Key + ".transcript_wait"
	Retries            = Key + ".retries"
	// Places a summary goes, as the deliveries of scheduled jobs name them
	Deliver = Key + ".deliver"
	// Posting through Microsoft Graph as a person: their token, and the chat or the channel of a team
	GraphToken   = Key + ".graph_token"
	TeamsChat    = Key + ".teams_chat"
	TeamsTeam    = Key + ".teams_team"
	TeamsChannel = Key + ".teams_channel"
	// A Notion database each summary becomes a page of, and the names of its properties
	NotionDatabase = Key + ".notion_database"
	NotionTitle    = Key + ".notion_title"
	NotionSummary  = Key + ".notion_summary"
	NotionMeeting  = Key + ".notion_meeting"
	// A Linear team each summary becomes an issue of
	LinearTeam = Key + ".linear_team"
	// Jobs kept
	Keep = Key + ".keep"
)

// Resources of Graph a subscription may be of
const (
	Transcripts = "communications/onlineMeetings/getAllTranscripts"
	Recordings  = "communications/onlineMeetings/getAllRecordings"
	CallRecords = "communications/callRecords"
)

// Variables of the secrets the sinks of Notion and Linear take
const (
	NotionKey = "NOTION_API_KEY"
	LinearKey = "LINEAR_API_KEY"
)
