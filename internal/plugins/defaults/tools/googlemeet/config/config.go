package config

// Settings each profile has for the bot that sits in Google Meet calls
const (
	Key = "meet"
	// Name the bot joins under, whether it says in the call's chat who it is, and what it says
	Name         = Key + ".name"
	Announce     = Key + ".announce"
	Announcement = Key + ".announcement"
	// The bot joins as a guest or as the Google account signed in to its own browser profile
	Identity = Key + ".identity"
	// Whether the bot only listens or speaks too, unless a call says otherwise
	Mode = Key + ".mode"
	// How the bot's voice reaches the call
	VoiceRoute = Key + ".voice_route"
	// How long the bot waits to be let in, and how long it stays in a call at most
	LobbyTimeout = Key + ".lobby_timeout"
	Duration     = Key + ".duration"
	// The window of the bot's browser shows
	Headed = Key + ".headed"
	// A summary of each call once it ends, and where it goes when the call names no place
	Summary = Key + ".summary"
	Deliver = Key + ".deliver"
	// People in a chat app may have the bot join, speak in and leave calls
	FromChats = Key + ".from_chats"
	// Transcripts of past calls kept
	Keep = Key + ".keep"
)

// Ways the bot joins a call
const (
	Guest    = "guest"
	SignedIn = "signed_in"
)

// What the bot does in a call
const (
	// Writes down what is said, its microphone off
	Transcribe = "transcribe"
	// Writes down what is said and says what the agent asks it to
	Speak = "speak"
)

// Ways the bot's voice reaches a call
const (
	// The device where this computer has one ready, else the page
	Auto = "auto"
	// Fed to the call's microphone inside its page
	Page = "page"
	// A virtual microphone of this computer: a PulseAudio sink on Linux, BlackHole on macOS
	Device = "device"
)

// Name the bot joins under when the settings name none
const DefaultName = "icebath notetaker"

// What the bot writes in the call's chat as it is let in when the settings say nothing else; {name} is the name it joined under
const DefaultAnnouncement = "Hi, I'm {name}, an AI notetaker run with icebath. I'm writing down what is said in this call from its " +
	"captions, for the person who brought me here. Ask them if you'd rather I left."
