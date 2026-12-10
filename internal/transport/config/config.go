package config

const Key = "transports"

// Shared request and streaming timeout settings across providers.
const (
	// Maximum request duration in seconds before timing out.
	APITimeout = Key + ".api_timeout"
	// CallStaleTimeout limits idle time in seconds on non-streaming requests (0 uses model and request defaults).
	CallStaleTimeout = Key + ".api_call_stale_timeout"
	// Idle seconds before retrying a stream, plus the local-network override.
	StreamStaleTimeout = Key + ".stream_stale_timeout"
	LocalStaleTimeout  = Key + ".local_stream_stale_timeout"
	// Maximum duration in seconds for a single streaming reply (0 disables the limit).
	StreamMaxLifetime = Key + ".stream_max_lifetime"
	// Socket read timeout in seconds for streaming responses.
	StreamReadTimeout = Key + ".stream_read_timeout"
	// Maximum retry count for streams that fail before sending data.
	StreamRetries = Key + ".stream_retries"
	// Consecutive stalled streams before immediately failing further session requests (0 disables).
	StaleGiveup = Key + ".stream_stale_giveup"
	// Extra headers sent with every OpenAI-compatible API request, overriding built-in headers.
	DefaultHeaders = Key + ".default_headers"
	// Grace period in seconds to keep a stream open after receiving the final response.
	StreamDrainTimeout = Key + ".stream_drain_timeout"
	// Provider prompt cache duration: 5m, 1h, auto, or off.
	PromptCacheTTL = Key + ".prompt_cache_ttl"
	// Echo earlier model reasoning on replayed assistant turns for gateways that require it on tool calls.
	ReasoningEcho = Key + ".reasoning_echo"
)

// Supported PromptCacheTTL values.
const (
	CacheShort = "5m"
	CacheLong  = "1h"
	CacheAuto  = "auto"
	CacheOff   = "off"
)

// Environment variable overrides.
const (
	StreamReadTimeoutEnv = "ICEBATH_STREAM_READ_TIMEOUT"
	StreamRetriesEnv     = "ICEBATH_STREAM_RETRIES"
	StaleGiveupEnv       = "ICEBATH_STREAM_STALE_GIVEUP"
)
