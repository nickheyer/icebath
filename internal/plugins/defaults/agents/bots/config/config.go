package config

// Config keys for inter-bot messaging, read from the target profile.
const (
	Key = "bots"
	// Injects the teammate roster and messaging rules into the profile's Bot Session.
	Teammates = Key + ".teammates"
	// Maximum time an incoming bot message waits in the Bot Session queue before timing out.
	QueueWait = Key + ".queue_wait"
	// Maximum time a queued bot or user message waits before expiring (read from the target profile, or the sender profile for peer and
	// relayed bots). Results and failure reports of background runs never expire.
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
	// Delivers failed job reports into the profile's Bot Session.
	Failures = Key + ".failures"
	// Extra slash commands (besides skill commands) that other local bots, peer icebath bots, or room hosts can run in this profile.
	Commands = Key + ".commands"
	// Session-scoped override marking a session as a Bot Session.
	Chat = Key + ".chat"
)
