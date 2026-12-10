package config

// Config keys for inter-bot messaging, read from the target profile.
const (
	Key = "bots"
	// Injects the teammate roster and messaging rules into the profile's Bot Session.
	Teammates = Key + ".teammates"
	// Maximum time an incoming bot message waits in the Bot Session queue before timing out.
	QueueWait = Key + ".queue_wait"
	// Maximum time a queued delivery waits before expiring (read from the target profile, or sender profile for peer bots).
	EnvelopeTTL = Key + ".envelope_ttl"
	// Enables loop protection on incoming bot messages.
	LoopGuard = Key + ".loop_guard"
	// Rate-limit thresholds and cooldown duration for the loop guard.
	LoopMessages = Key + ".loop_messages"
	LoopWindow   = Key + ".loop_window"
	LoopPause    = Key + ".loop_pause"
	// Maximum exchange hop count (reset by user or job messages) and whether bot replies expect answers.
	LoopHops    = Key + ".loop_hops"
	LoopReplies = Key + ".loop_replies"
	// Session-scoped override marking a session as a Bot Session.
	Chat = Key + ".chat"
)
