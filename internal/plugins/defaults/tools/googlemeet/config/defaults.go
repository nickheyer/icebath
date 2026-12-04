package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func identities() []config.Option {
	return []config.Option{
		{Value: Guest, Title: "Guest", About: "Request admission using the configured bot name"},
		{Value: SignedIn, Title: "Signed in", About: "Use the Google account connected through /meet signin"},
	}
}

func modes() []config.Option {
	return []config.Option{
		{Value: Transcribe, Title: "Listen", About: "Transcribe the call with the microphone off"},
		{Value: Speak, Title: "Listen and speak", About: "Also speak using the profile's voice"},
	}
}

func routes() []config.Option {
	return []config.Option{
		{Value: Auto, Title: "Automatic", About: "Use an available audio device, otherwise browser audio"},
		{Value: Page, Title: "Browser", About: "Send audio through the browser, with nothing extra to install"},
		{Value: Device, Title: "Audio device", About: "Virtual microphone using PulseAudio on Linux or BlackHole on macOS"},
	}
}

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Google Meet",
		About: "Join, transcribe, and summarize Google Meet calls",
		Group: config.GroupAbilities,
		Order: 85,
		Settings: []config.Setting{
			{Key: Name, Title: "Display name", About: "Bot name shown to meeting participants.",
				Help: "Choose a name that identifies it as a bot.", Default: DefaultName},
			{Key: Announce, Title: "Announce", About: "Introduce the bot and announce note-taking in meeting chat.",
				Default: true},
			{Key: Announcement, Title: "Introduction", About: "Message to post when the bot joins a call.",
				Help: "Use {name} for the bot's display name.", Default: DefaultAnnouncement},
			{Key: Identity, Title: "Join as", About: "Join as a guest or a signed-in Google account.",
				Help: "Use /meet signin to connect a Google account in your browser. Signed-in bots skip the lobby when their account is invited.", Default: Guest, Options: identities},
			{Key: Mode, Title: "Mode", About: "Allow transcription only or transcription and speech.", Default: Transcribe,
				Options: modes},
			{Key: VoiceRoute, Title: "Audio route", About: "How to send the bot's speech into the call.",
				Help: "On macOS, select BlackHole 2ch as the input in System Settings, Sound to use the audio device route.", Default: Auto,
				Options: routes, Advanced: true},
			{Key: LobbyTimeout, Title: "Lobby timeout", About: "Maximum time to wait for admission.",
				Default: 5 * time.Minute, Min: config.Bound(10 * time.Second), Env: []string{"ICEBATH_MEET_LOBBY_TIMEOUT"}},
			{Key: Duration, Title: "Call duration", About: "Default maximum time to stay in a call.",
				Default: time.Duration(0), Empty: true, Min: config.Bound(0)},
			{Key: Headed, Title: "Show browser", About: "Show the bot's browser window when a display is available.",
				Default: false, Advanced: true},
			{Key: Summary, Title: "Summary", About: "Summarize and deliver each call after it ends.", Default: true},
			{Key: Deliver, Title: "Summary destination", About: "Default delivery destination for meeting summaries.",
				Help: "Use scheduled-job destination syntax. Leave empty to send the summary to the session that started the call.", Default: "",
				Empty: true},
			{Key: FromChats, Title: "Chat control", About: "Allow chat commands to join, speak in, leave, or read calls.",
				Help: "Chat command permissions control access. Call status is visible in all chats.", Default: true},
			{Key: Keep, Title: "Transcript limit", About: "Maximum meeting transcripts to keep.", Default: 50,
				Counts: "transcripts", Least: config.Num(1), Advanced: true},
		},
	}})
}
