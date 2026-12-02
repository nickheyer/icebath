package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func identities() []config.Option {
	return []config.Option{
		{Value: Guest, Title: "A guest", About: "Asks to be let in under the name above"},
		{Value: SignedIn, Title: "Signed in", About: "Joins as the Google account signed in with /meet signin"},
	}
}

func modes() []config.Option {
	return []config.Option{
		{Value: Transcribe, Title: "Listen", About: "Writes down what is said, microphone off"},
		{Value: Speak, Title: "Listen and speak", About: "Also says what the agent asks, in the voice of the profile"},
	}
}

func routes() []config.Option {
	return []config.Option{
		{Value: Auto, Title: "Best ready", About: "The audio device where one is ready, else the page"},
		{Value: Page, Title: "The page", About: "Fed to the microphone inside the page of the call, nothing to install"},
		{Value: Device, Title: "Audio device", About: "A virtual microphone: PulseAudio on Linux, BlackHole on macOS"},
	}
}

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Google Meet",
		About: "A bot that sits in Google Meet calls for you",
		Group: config.GroupAbilities,
		Order: 85,
		Settings: []config.Setting{
			{Key: Name, Title: "Name in the call", About: "The name the bot joins calls under, which everyone in the call sees.",
				Help: "Make it clear that it is a bot, such as Ann's notetaker.", Default: DefaultName},
			{Key: Announce, Title: "Say who it is", About: "Write in the chat of each call who the bot is and that it takes notes.",
				Default: true},
			{Key: Announcement, Title: "Introduction", About: "What the bot writes in the chat of a call once it is let in.",
				Help: "{name} stands for the name it joined under.", Default: DefaultAnnouncement},
			{Key: Identity, Title: "Join as", About: "Whether the bot joins as a guest or signed in to Google.",
				Help: "Sign in with /meet signin, which opens a browser for you to sign in to Google once. A signed in bot skips the lobby of " +
					"calls its account is invited to.", Default: Guest, Options: identities},
			{Key: Mode, Title: "Default mode", About: "Whether the bot only listens or may also speak in a call.", Default: Transcribe,
				Options: modes},
			{Key: VoiceRoute, Title: "Speaking through", About: "How the voice of the bot reaches the call when it speaks.",
				Help: "On macOS the audio device needs BlackHole 2ch chosen as the input in System Settings, Sound.", Default: Auto,
				Options: routes, Advanced: true},
			{Key: LobbyTimeout, Title: "Wait to be let in", About: "How long the bot waits in the lobby before it gives up.",
				Default: 5 * time.Minute, Min: config.Bound(10 * time.Second), Env: []string{"ICEBATH_MEET_LOBBY_TIMEOUT"}},
			{Key: Duration, Title: "Longest call", About: "How long the bot stays in a call at most, unless the call says otherwise.",
				Default: time.Duration(0), Zero: "No limit", Min: config.Bound(0)},
			{Key: Headed, Title: "Show the browser", About: "Show the window of the browser of the bot where the computer has a display.",
				Default: false, Advanced: true},
			{Key: Summary, Title: "Summarize at the end", About: "Write a summary of each call once it ends and deliver it.", Default: true},
			{Key: Deliver, Title: "Summary goes to", About: "Where the summary goes when the call names no place.",
				Help: "Places as scheduled jobs name them, such as telegram or session:<id>.", Default: "", Zero: "The asking chat"},
			{Key: FromChats, Title: "Join from chat apps", About: "Let people in a chat app have the bot join, speak in, leave or read a call.",
				Help: "The commands a chat app lets each person run decide who may. Every chat may see how a call stands.", Default: true},
			{Key: Keep, Title: "Transcripts kept", About: "How many transcripts of past calls stay in the profile.", Default: 50,
				Counts: "transcripts", Least: config.Num(1), Advanced: true},
		},
	}})
}
