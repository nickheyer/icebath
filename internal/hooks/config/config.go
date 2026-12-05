package config

const (
	Key = "hooks"
	// CallbackTimeout is the time limit for a hook, in seconds. Zero leaves hooks unlimited.
	CallbackTimeout = Key + ".callback_timeout"
	// StreamReasoning passes the model's reasoning to hooks while it streams.
	StreamReasoning = Key + ".stream_reasoning"
	// PayloadMaxChars is the character limit for the request and response views passed to a hook. Zero leaves the views unlimited.
	PayloadMaxChars = Key + ".payload_max_chars"
)

// Where long text a hook hands the turn is saved, a preview kept in its place
const (
	SpillKey         = Key + ".output_spill"
	SpillEnabled     = SpillKey + ".enabled"
	SpillMaxChars    = SpillKey + ".max_chars"
	SpillPreviewHead = SpillKey + ".preview_head"
	SpillPreviewTail = SpillKey + ".preview_tail"
	SpillDirectory   = SpillKey + ".directory"
)
