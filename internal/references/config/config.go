package config

const (
	Key = "references"
	// The @ references of a message attach what they name
	Enabled = Key + ".enabled"
	// References one message attaches at most
	Max = Key + ".max_per_message"
	// Shares of the model's window what a message attaches may take before the model and the person are warned, and before the message is
	// not sent
	WarnShare   = Key + ".warn_share"
	RefuseShare = Key + ".refuse_share"
	// What a path outside the session's folder needs from the terminal app and code editors
	Outside = Key + ".outside_folder"
	// People who write in chat apps may attach with @
	Chats = Key + ".chat_apps"
)

// Values of outside_folder
const (
	OutsideAsk   = "ask"
	OutsideAllow = "allow"
	OutsideNever = "never"
)

// Defaults of the limits: 16 references a message, a warning at a quarter of the window and a refusal at half of it
const (
	DefaultMax    = 16
	DefaultWarn   = 0.25
	DefaultRefuse = 0.5
)
