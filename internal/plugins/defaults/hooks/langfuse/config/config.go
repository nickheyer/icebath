package config

// Settings each profile has for the traces it sends to a Langfuse project
const (
	Key = "langfuse"
	// The profile sends its traces: off until a person turns it on, keys set
	Enabled = Key + ".enabled"
	// Keys of the Langfuse project, the public one and the secret one
	PublicKey = Key + ".public_key"
	SecretKey = Key + ".secret_key"
	// Address of the Langfuse the traces go to, Langfuse Cloud's or a server of the person's own
	BaseURL = Key + ".base_url"
	// How much of what sessions say the traces carry: none of it, masked, or all of it
	Capture = Key + ".capture"
	// Traces of a chat app's session name the person who wrote as the user of the trace
	EndUser = Key + ".end_user"
	// Share of the turns traced
	SampleRate = Key + ".sample_rate"
	// Environment and release the traces are marked with
	Environment = Key + ".environment"
	Release     = Key + ".release"
	// Images and videos the traces carry go up to Langfuse's storage of media
	Media = Key + ".media"
	// Most characters of one text, and how deep a nested value is kept
	MaxChars = Key + ".max_chars"
	MaxDepth = Key + ".max_depth"
	// Most observations one request carries, how long an ended one waits for more, and most that wait in all
	Batch    = Key + ".batch"
	Interval = Key + ".interval"
	Queue    = Key + ".queue"
	// Longest one request to Langfuse may take, and how long a batch Langfuse did not take is tried again
	Timeout = Key + ".timeout"
	Retry   = Key + ".retry"
	// Each step of the tracing is said in the log
	Verbose = Key + ".verbose"
)

// What the traces carry of what sessions say
const (
	// Shapes and sizes alone: no text of a prompt, a reply, a tool's arguments or result
	CaptureMetadata = "metadata"
	// Text masked by icebath's redaction of what leaves the computer, then cut to size
	CaptureSanitized = "sanitized"
	// Text as it is, cut to size, the profile's own secrets alone masked
	CaptureFull = "full"
)

// Langfuse Cloud in the EU, which traces go to when no other address is set
const DefaultBaseURL = "https://cloud.langfuse.com"
