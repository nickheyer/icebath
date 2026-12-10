package config

// Google Meet per-profile setting keys.
const (
	Key = "meet"
	// Display name and chat introduction settings.
	Name         = Key + ".name"
	Announce     = Key + ".announce"
	Announcement = Key + ".announcement"
	// Authentication mode (guest or signed-in Google account).
	Identity = Key + ".identity"
	// Default participation mode (transcribe or speak).
	Mode = Key + ".mode"
	// Audio output routing mode.
	VoiceRoute = Key + ".voice_route"
	// Lobby wait and maximum call duration limits.
	LobbyTimeout = Key + ".lobby_timeout"
	Duration     = Key + ".duration"
	// Whether to show a visible browser window.
	Headed = Key + ".headed"
	// Post-call summary and default delivery target.
	Summary = Key + ".summary"
	Deliver = Key + ".deliver"
	// Allow chat commands to control calls.
	FromChats = Key + ".from_chats"
	// Maximum stored call transcripts.
	Keep = Key + ".keep"
)

// Identity options for joining calls.
const (
	Guest    = "guest"
	SignedIn = "signed_in"
)

// Call participation modes.
const (
	// Transcribe captions only.
	Transcribe = "transcribe"
	// Transcribe captions and speak on request.
	Speak = "speak"
)

// Audio routing options for bot speech.
const (
	// Use a virtual audio device if ready, otherwise browser audio.
	Auto = "auto"
	// Route speech through the call page.
	Page = "page"
	// Route speech through a host virtual microphone (PulseAudio on Linux, BlackHole on macOS).
	Device = "device"
)

// Default bot display name when unconfigured.
const DefaultName = "icebath notetaker"

// Default chat introduction posted after admission; {name} expands to the active bot name.
const DefaultAnnouncement = "Hi, I'm {name}, an AI notetaker. I'm taking notes from this call's captions for the user who invited me. " +
	"Ask them if you want me to leave."
