package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func resources() []config.Option {
	return []config.Option{
		{Value: Transcripts, Title: "Transcripts", About: "Meeting transcripts"},
		{Value: Recordings, Title: "Recordings", About: "Meeting recordings when no transcript is available"},
		{Value: CallRecords, Title: "Call records", About: "Call participants and duration"},
	}
}

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Teams meetings",
		About: "Automatic summaries from meeting transcripts",
		Group: config.GroupSessions,
		Order: 75,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Enabled", About: "Send Teams meeting content to a model for summarization.",
				Help: "Transcripts are sent to the meeting-summary helper model. Summaries go to the destinations below. Configure the app and webhook under Microsoft Graph.", Default: false},
			{Key: Resources, Title: "Resources", About: "Meeting resources to subscribe to.", Default: []string{Transcripts},
				Options: resources},
			{Key: Deliver, Title: "Summary destination", About: "Delivery destination using scheduled-job syntax.", Default: "", Empty: true},
			{Key: TranscriptRequired, Title: "Require transcript", About: "Require a transcript instead of using a recording.",
				Default: false, Advanced: true},
			{Key: RecordingFallback, Title: "Transcribe recordings", About: "Transcribe recordings when no transcript is available.",
				Help:    "Downloads the recording, extracts audio with ffmpeg, and uses the profile's speech-to-text service.",
				Default: true, Advanced: true},
			{Key: TranscriptMinChars, Title: "Minimum transcript length", About: "Treat shorter transcripts as missing.",
				Default: 80, Counts: "characters", Least: config.Num(0), Advanced: true},
			{Key: TranscriptWait, Title: "Transcript retry delay", About: "Initial delay before checking again for a transcript.",
				Help:    "Teams may take a few minutes to publish a transcript. Each retry doubles the delay.",
				Default: 5 * time.Minute, Min: config.Bound(30 * time.Second), Advanced: true},
			{Key: Retries, Title: "Attempts", About: "Maximum processing attempts per meeting.", Default: 8, Counts: "tries",
				Least: config.Num(1), Advanced: true},
			{Key: GraphToken, Title: "Graph token", About: "User access token for posting summaries through Graph.",
				Help: "Requires ChatMessage.Send or ChannelMessage.Send. Not needed when sending through the Teams chat app.", Default: "", Secret: true,
				Empty: true, Env: []string{"TEAMS_GRAPH_ACCESS_TOKEN"}, Advanced: true},
			{Key: TeamsChat, Title: "Graph chat", About: "Chat ID for Graph summary delivery.", Default: "", Empty: true,
				Env: []string{"TEAMS_CHAT_ID"}, Advanced: true},
			{Key: TeamsTeam, Title: "Graph team", About: "Team ID for Graph channel delivery.", Default: "",
				Empty: true, Env: []string{"TEAMS_TEAM_ID"}, Advanced: true},
			{Key: TeamsChannel, Title: "Graph channel", About: "Channel ID within the selected team.", Default: "", Empty: true,
				Env: []string{"TEAMS_CHANNEL_ID"}, Advanced: true},
			{Key: NotionDatabase, Title: "Notion database", About: "Notion database ID for creating summary pages.",
				Help: "Uses NOTION_API_KEY from the profile's secrets.", Default: "", Empty: true, Advanced: true},
			{Key: NotionTitle, Title: "Notion title", About: "Database property for page titles.", Default: "Name", Advanced: true},
			{Key: NotionSummary, Title: "Notion summary", About: "Text property for the summary.", Default: "", Empty: true,
				Advanced: true},
			{Key: NotionMeeting, Title: "Notion meeting ID", About: "Text property for the meeting ID.", Default: "", Empty: true,
				Advanced: true},
			{Key: LinearTeam, Title: "Linear team", About: "Linear team ID for creating summary issues.",
				Help: "Uses LINEAR_API_KEY from the profile's secrets.", Default: "", Empty: true, Advanced: true},
			{Key: Keep, Title: "Meeting limit", About: "Maximum meetings and summaries to retain.", Default: 500,
				Counts: "meetings", Least: config.Num(10), Advanced: true},
		},
	}})
}
