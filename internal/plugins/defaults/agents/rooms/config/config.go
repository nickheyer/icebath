package config

// Settings of the rooms, kept once for every profile, as every profile shares them
const (
	Key = "rooms"
	// Most rounds of replies the members take after one message of the person before the discussion pauses
	MaxRounds = Key + ".discussion.max_rounds"
	// Most replies the members post after one message of the person before the discussion pauses
	MaxMessages = Key + ".discussion.max_messages"
	// Profiles a room may seat, any profile when none is named
	Profiles = Key + ".profiles"
)
