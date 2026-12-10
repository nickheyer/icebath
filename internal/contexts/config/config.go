package config

const (
	Key = "context"
	// Engine selects the context management implementation for new sessions.
	Engine = Key + ".engine"
	// Compressor is the built-in summarizing context engine.
	Compressor = "compressor"
)

// StartShare is the default context-window fraction at which summarization begins.
const StartShare = 0.5

// Session compaction and pruning setting keys.
const (
	CompressionKey = Key + ".compression"
	Enabled        = CompressionKey + ".enabled"
	Threshold      = CompressionKey + ".threshold"
	// ThresholdTokens sets an absolute token threshold overriding the window share when positive.
	ThresholdTokens = CompressionKey + ".threshold_tokens"
	// ModelThresholds configures per-model start shares, with provider:model entries taking precedence over bare model names.
	ModelThresholds = CompressionKey + ".model_thresholds"
	TargetRatio     = CompressionKey + ".target_ratio"
	ProtectFirstN   = CompressionKey + ".protect_first_n"
	ProtectLastN    = CompressionKey + ".protect_last_n"
	MinTailUsers    = CompressionKey + ".min_tail_user_messages"
	TailMode        = CompressionKey + ".tail_mode"
	InPlace         = CompressionKey + ".in_place"
	PrepareAhead    = CompressionKey + ".prepare_ahead"
	MaxAttempts     = CompressionKey + ".max_attempts"
	AbortOnFailure  = CompressionKey + ".abort_on_summary_failure"
	// CheckpointRequired blocks compaction until a memory provider saves a session checkpoint.
	CheckpointRequired = CompressionKey + ".checkpoint_required"
	ProgressNotices    = CompressionKey + ".progress_notices"
	// IdleTimeout and TotalCeiling bound inactivity and total duration for summarization calls.
	IdleTimeout  = CompressionKey + ".context_timeout_seconds"
	TotalCeiling = CompressionKey + ".context_total_ceiling_seconds"
	IdleCompact  = CompressionKey + ".idle_compact_after_seconds"

	PruneTokens       = CompressionKey + ".proactive_prune_tokens"
	PruneMinChars     = CompressionKey + ".proactive_prune_min_result_chars"
	PruneMinReclaim   = CompressionKey + ".proactive_prune_min_reclaim_tokens"
	MicroCompact      = CompressionKey + ".micro_compact"
	MicroEveryNTurns  = CompressionKey + ".micro_compact_every_n_turns"
	MicroDefragTokens = CompressionKey + ".micro_compact_defrag_threshold_tokens"

	// ProviderStart uses the provider-declared start share instead of Threshold when available.
	ProviderStart       = CompressionKey + ".provider_start"
	ProviderStartNotice = CompressionKey + ".provider_start_notice"

	CodexNative           = CompressionKey + ".codex_responses_native"
	CodexCompactThreshold = CompressionKey + ".codex_responses_compact_threshold"
)

// Memory trimming setting keys.
const (
	TrimKey = Key + ".memory_trim"
	// TrimEnabled enables returning unused Go heap memory to the OS.
	TrimEnabled = TrimKey + ".enabled"
	// TrimCooldown sets the minimum interval between memory trims.
	TrimCooldown = TrimKey + ".cooldown_seconds"
	// TrimLogLeast sets the minimum resident memory change (in MB) required to log a trim.
	TrimLogLeast = TrimKey + ".info_log_min_delta_mb"
	// TrimLogEvery logs one trim out of every N trims.
	TrimLogEvery = TrimKey + ".log_every_n"
)

// Supported TailMode values.
const (
	TailLean   = "lean"
	TailLegacy = "legacy"
)
