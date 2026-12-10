package config

// Settings of the bots, read of the profile whose Bot Session a message goes into
const (
	Key = "bots"
	// The Bot Session of the profile, when it is a bot, is told who its teammates are and may message them
	Teammates = Key + ".teammates"
	// Longest a message of another bot waits behind what goes on in the Bot Session before it is given up as not delivered
	QueueWait = Key + ".queue_wait"
	// Longest a message, a result or a failure waits to be taken up before it is refused as not delivered, whoever sent it and whatever is
	// ahead of it: read of the profile it goes to, or of the profile that sent one to a bot of a peer
	EnvelopeTTL = Key + ".envelope_ttl"
	// Messages of other bots into the Bot Session are counted, and refused for a while once there are too many
	LoopGuard = Key + ".loop_guard"
	// Most messages of other bots within the window, the window, and how long they are refused once the guard stopped them
	LoopMessages = Key + ".loop_messages"
	LoopWindow   = Key + ".loop_window"
	LoopPause    = Key + ".loop_pause"
	// Most messages of one exchange between bots, which a person or a job starts anew, and whether a reply to a bot expects an answer
	LoopHops    = Key + ".loop_hops"
	LoopReplies = Key + ".loop_replies"
	// The session is a Bot Session: set among the session's own settings as it is made, never in a profile's
	Chat = Key + ".chat"
)
