package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

func resources() []config.Option {
	return []config.Option{
		{Value: Transcripts, Title: "Transcripts", About: "Meeting transcripts"},
		{Value: Recordings, Title: "Recordings", About: "Meeting recordings when no transcript is available"},
		{Value: CallRecords, Title: "Call records", About: "Call participants and duration"},
	}
}

func modes() []config.Option {
	return []config.Option{
		{Value: ModeAuto, Title: "Automatic", About: "Webhook when a URL is set, otherwise Graph"},
		{Value: ModeWebhook, Title: "Incoming webhook", About: "Post through a Teams incoming webhook URL"},
		{Value: ModeGraph, Title: "Graph", About: "Post to a chat or team channel through Graph"},
	}
}

func Register(cfg *config.Config) {
	// What the incoming webhook addresses summaries are posted to look like, so one is masked wherever it shows up: a connector
	// address ends in its secret, and a workflow address carries it as the sig parameter. The repeats are bounded, so a long address
	// is read in linear time.
	cfg.Register(config.Credentials{Shapes: []config.CredentialShape{
		{Address: `(https?://[A-Za-z0-9.-]*\.?(?:webhook\.office\.com\.?(?::\d+)?/webhookb2|outlook\.office\.com\.?(?::\d+)?/webhook)/)` +
			`([\p{L}\p{N}_@/%+=-]{8,})`},
		{Address: `(https?://[A-Za-z0-9.-]+\.(?:logic\.azure\.com|api\.powerplatform\.com)\.?(?::\d+)?/` +
			`(?:[^?#"'<>/` + strs.SpaceClass + `]{1,128}/){0,8}workflows/[^?#"'<>` + strs.SpaceClass + `]{1,512}?\?` +
			`(?:[^#"'<>` + strs.SpaceClass + `]{0,1024}?&)?sig=)([A-Za-z0-9_%-]{8,})`},
	}})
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
			{Key: TeamsMode, Title: "Teams posting", About: "How summaries are posted to Teams.",
				Help:    "Automatic uses the incoming webhook when its URL is set, otherwise Graph when a chat or team channel is set.",
				Default: ModeAuto, Options: modes, Env: []string{"TEAMS_DELIVERY_MODE"}, Advanced: true},
			{Key: TeamsWebhook, Title: "Incoming webhook", About: "Teams incoming webhook URL that receives summaries.",
				Help: "Create one from the channel's Workflows or Connectors menu.", Default: "", Secret: true, Empty: true,
				Starts: []string{"https://"}, Env: []string{"TEAMS_INCOMING_WEBHOOK_URL"}, Advanced: true},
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
