package config

const (
	Key = "pause"
	// Stop the replies and the runs going on as a stop comes into force
	Interrupt = Key + ".interrupt"
	// People a chat app lets run every command may pause icebath and lift it from the chat
	Chats = Key + ".chats"
)
