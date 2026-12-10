package config

const (
	Key = "references"
	// Enables expansion of @ references in messages.
	Enabled = Key + ".enabled"
	// Maximum number of @ references expanded per message.
	Max = Key + ".max_per_message"
	// Context window fractions for warning and blocking message attachments.
	WarnShare   = Key + ".warn_share"
	RefuseShare = Key + ".refuse_share"
	// Access policy for files outside the session working directory.
	Outside = Key + ".outside_folder"
	// Allows chat app users to attach @ references.
	Chats = Key + ".chat_apps"
)

// Values for Outside.
const (
	OutsideAsk   = "ask"
	OutsideAllow = "allow"
	OutsideNever = "never"
)

// Default limits for per-message reference count and context window shares.
const (
	DefaultMax    = 16
	DefaultWarn   = 0.25
	DefaultRefuse = 0.5
)
