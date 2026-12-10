package config

// Configuration keys for per-profile Langfuse trace export.
const (
	Key = "langfuse"
	// Enables trace export once keys are configured.
	Enabled = Key + ".enabled"
	// Langfuse project API keys.
	PublicKey = Key + ".public_key"
	SecretKey = Key + ".secret_key"
	// Target Langfuse server URL.
	BaseURL = Key + ".base_url"
	// Content capture mode (metadata, sanitized, or full).
	Capture = Key + ".capture"
	// Includes chat sender user IDs in traces.
	EndUser = Key + ".end_user"
	// Fraction of turns sampled for tracing.
	SampleRate = Key + ".sample_rate"
	// Environment and release labels attached to traces.
	Environment = Key + ".environment"
	Release     = Key + ".release"
	// Enables uploading session images and videos to Langfuse media storage.
	Media = Key + ".media"
	// Character truncation limit and maximum nesting depth for captured values.
	MaxChars = Key + ".max_chars"
	MaxDepth = Key + ".max_depth"
	// Export batch size, flush interval, and maximum queued observations.
	Batch    = Key + ".batch"
	Interval = Key + ".interval"
	Queue    = Key + ".queue"
	// HTTP request timeout and retry window for failed batches.
	Timeout = Key + ".timeout"
	Retry   = Key + ".retry"
	// Enables detailed tracing logs.
	Verbose = Key + ".verbose"
)

// Capture mode constants.
const (
	// Capture only value types and sizes without text content.
	CaptureMetadata = "metadata"
	// Redact sensitive values before truncation.
	CaptureSanitized = "sanitized"
	// Include full text, masking only configured profile secrets.
	CaptureFull = "full"
)

// DefaultBaseURL is the default Langfuse Cloud EU endpoint.
const DefaultBaseURL = "https://cloud.langfuse.com"
