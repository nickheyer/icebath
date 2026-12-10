package config

// Global room configuration keys shared across all profiles
const (
	Key = "rooms"
	// Maximum reply rounds per user message before the discussion pauses
	MaxRounds = Key + ".discussion.max_rounds"
	// Maximum member replies per user message before the discussion pauses
	MaxMessages = Key + ".discussion.max_messages"
	// Profiles allowed as members in new rooms (all profiles if empty)
	Profiles = Key + ".profiles"
)
