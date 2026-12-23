package config

import transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"

const (
	Key = transportconfig.Key + ".codex_responses"
	// Timeout in seconds before retrying a stream when no initial event arrives (0 disables).
	FirstEventTimeout = Key + ".ttfb_timeout"
	// Idle timeout in seconds after the first event (empty derives from request size).
	EventTimeout = Key + ".event_stale_timeout"
	// Token threshold above which FirstEventTimeout relaxes toward EventTimeout (0 disables).
	FirstEventLargeAbove = Key + ".ttfb_disable_above_tokens"
	// Prevents relaxing FirstEventTimeout for large requests.
	FirstEventStrict = Key + ".ttfb_strict"
	// Maximum adjusted FirstEventTimeout in seconds (0 removes the cap).
	FirstEventMax = Key + ".ttfb_max"
	// Maximum adjusted idle timeout in seconds (0 removes the cap).
	HardTimeout = Key + ".hard_timeout"
	// Preferred response verbosity: low, medium, high, or empty to use the model default.
	TextVerbosity = Key + ".text_verbosity"
	// Zstd-compress request bodies sent to ChatGPT's Codex endpoint.
	Compress = Key + ".compress_codex"
)

// Environment variable names overriding Codex Responses timeout settings.
const (
	FirstEventTimeoutEnv    = "ICEBATH_CODEX_TTFB_TIMEOUT_SECONDS"
	EventTimeoutEnv         = "ICEBATH_CODEX_EVENT_STALE_TIMEOUT_SECONDS"
	FirstEventLargeAboveEnv = "ICEBATH_CODEX_TTFB_DISABLE_ABOVE_TOKENS"
	FirstEventStrictEnv     = "ICEBATH_CODEX_TTFB_STRICT"
	FirstEventMaxEnv        = "ICEBATH_CODEX_TTFB_MAX_SECONDS"
	HardTimeoutEnv          = "ICEBATH_CODEX_HARD_TIMEOUT_SECONDS"
)
