package config

const (
	Key = "pause"
	// Interrupt cancels active replies and runner jobs when pausing
	Interrupt = Key + ".interrupt"
	// Chats allows authorized chat users to run /pause and /unpause
	Chats = Key + ".chats"
)
