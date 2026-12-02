package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func resources() []config.Option {
	return []config.Option{
		{Value: Transcripts, Title: "Transcripts", About: "Each transcript Teams makes of a meeting"},
		{Value: Recordings, Title: "Recordings", About: "Each recording of a meeting, read when it has no transcript"},
		{Value: CallRecords, Title: "Call records", About: "Each call record, with who took part and for how long"},
	}
}

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Teams meetings",
		About: "Summaries of Microsoft Teams meetings",
		Group: config.GroupSessions,
		Order: 75,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Summarize meetings", About: "Summarize each Teams meeting Microsoft tells of, sending what was said to a model.",
				Help: "The transcript of each meeting leaves Microsoft for the helper model of meeting summaries, and the summary goes to the " +
					"places named below. The app and the address are those under Microsoft Graph.", Default: false},
			{Key: Resources, Title: "Told of", About: "What of the meetings Microsoft tells of.", Default: []string{Transcripts},
				Options: resources},
			{Key: Deliver, Title: "Summary goes to", About: "Where each summary goes, as scheduled jobs name places.",
				Help:    "Such as teams:<chat>, which the Teams chat app posts to, or webhook:https://… for an incoming webhook.",
				Default: "", Zero: "A notice"},
			{Key: TranscriptRequired, Title: "Transcript only", About: "Wait for a transcript, never reading a recording instead.",
				Default: false, Advanced: true},
			{Key: RecordingFallback, Title: "Read recordings", About: "Turn the recording of a meeting with no transcript into text.",
				Help:    "It is downloaded, its sound taken out with ffmpeg, and turned into text by the speech to text of the profile.",
				Default: true, Advanced: true},
			{Key: TranscriptMinChars, Title: "Shortest transcript", About: "Fewer characters than this count as no transcript.",
				Default: 80, Counts: "characters", Least: config.Num(0), Advanced: true},
			{Key: TranscriptWait, Title: "Wait for a transcript", About: "How long a meeting waits before its transcript is looked for again.",
				Help:    "Teams writes a transcript a few minutes after a meeting ends. Each later try waits twice as long.",
				Default: 5 * time.Minute, Min: config.Bound(30 * time.Second), Advanced: true},
			{Key: Retries, Title: "Tries", About: "How many times a meeting is tried before it fails.", Default: 8, Counts: "tries",
				Least: config.Num(1), Advanced: true},
			{Key: GraphToken, Title: "Graph token", About: "A person's token that posts summaries into a chat or a channel through Graph.",
				Help: "Needs ChatMessage.Send or ChannelMessage.Send. The Teams chat app posts without one.", Default: "", Secret: true,
				Zero: "None", Env: []string{"TEAMS_GRAPH_ACCESS_TOKEN"}, Advanced: true},
			{Key: TeamsChat, Title: "Graph chat", About: "The chat id the Graph token posts summaries in.", Default: "", Zero: "None",
				Env: []string{"TEAMS_CHAT_ID"}, Advanced: true},
			{Key: TeamsTeam, Title: "Graph team", About: "The team whose channel the Graph token posts summaries in.", Default: "",
				Zero: "None", Env: []string{"TEAMS_TEAM_ID"}, Advanced: true},
			{Key: TeamsChannel, Title: "Graph channel", About: "The channel of that team.", Default: "", Zero: "None",
				Env: []string{"TEAMS_CHANNEL_ID"}, Advanced: true},
			{Key: NotionDatabase, Title: "Notion database", About: "The id of a Notion database each summary becomes a page of.",
				Help: "The key is NOTION_API_KEY among the secrets of the profile.", Default: "", Zero: "None", Advanced: true},
			{Key: NotionTitle, Title: "Notion title", About: "The title property of the database.", Default: "Name", Advanced: true},
			{Key: NotionSummary, Title: "Notion summary", About: "A text property the summary is put in.", Default: "", Zero: "None",
				Advanced: true},
			{Key: NotionMeeting, Title: "Notion meeting id", About: "A text property the meeting id is put in.", Default: "", Zero: "None",
				Advanced: true},
			{Key: LinearTeam, Title: "Linear team", About: "The id of a Linear team each summary becomes an issue of.",
				Help: "The key is LINEAR_API_KEY among the secrets of the profile.", Default: "", Zero: "None", Advanced: true},
			{Key: Keep, Title: "Meetings kept", About: "How many meetings and their summaries stay in the profile.", Default: 500,
				Counts: "meetings", Least: config.Num(10), Advanced: true},
		},
	}})
}
