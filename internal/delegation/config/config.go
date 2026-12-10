package config

import "time"

const (
	Key = "delegation"
	// Backend and Backends configure the subagent execution backend and per-backend settings.
	Backend  = Key + ".backend"
	Backends = Key + ".backends"
	// Default backend model, provider, request overrides, reasoning effort, service tier, and fallback providers.
	Model            = Key + ".model"
	Provider         = Key + ".provider"
	RequestOverrides = Key + ".request_overrides"
	ReasoningEffort  = Key + ".reasoning_effort"
	ServiceTier      = Key + ".service_tier"
	Fallbacks        = Key + ".fallback_providers"
	// FallbackSource selects which fallback models subagents try.
	FallbackSource = Key + ".fallback_source"
	// Concurrency, nesting depth, iteration limit, and one-shot child limit.
	MaxConcurrent      = Key + ".max_concurrent_children"
	MaxSpawnDepth      = Key + ".max_spawn_depth"
	MaxIterations      = Key + ".max_iterations"
	OneshotMaxChildren = Key + ".oneshot_max_children"
	// Maximum time sibling subagents wait for the first reply to start so they can reuse the prompt cache.
	PrefixStagger = Key + ".prefix_stagger_seconds"
	// Idle timeout in seconds before an inactive subagent is stopped.
	ChildTimeout = Key + ".child_timeout_seconds"
	// Retention TTL and maximum count of stopped subagents that retain their git worktrees for resuming.
	ResumableTTL = Key + ".resumable_ttl_hours"
	MaxResumable = Key + ".max_resumable"
	// Automatic resume toggle and deadline (in minutes after the first stop) for rate-limited or restarted subagents.
	AutoResume         = Key + ".auto_resume"
	AutoResumeDeadline = Key + ".auto_resume_deadline_minutes"
	// Token threshold at which a subagent compresses its session context.
	CompressionThreshold = Key + ".compression_threshold_tokens"
	// Maximum length of a subagent report returned inline before truncating and saving to a file.
	MaxSummaryChars = Key + ".max_summary_chars"
	// Chat app completion mode (inline vs. background) and per-subagent reporting.
	GatewayMode            = Key + ".gateway_mode"
	IndependentCompletions = Key + ".independent_completions"
	// Run each subagent in an isolated git worktree.
	WorktreeIsolation = Key + ".worktree_isolation"
	// Inherit the parent's MCP servers when subagents use restricted toolsets.
	InheritMCPToolsets = Key + ".inherit_mcp_toolsets"
	// Allow risky subagent commands without prompting instead of refusing them.
	SubagentAutoApprove = Key + ".subagent_auto_approve"
	// Forward background process notifications from subagents to the parent.
	SurfaceChildProcessNotifications = Key + ".surface_child_process_notifications"
)

// Supported fallback_source values.
const (
	FallbacksSession = "session"
	FallbacksThese   = "these"
	FallbacksNone    = "none"
)

// Supported gateway_mode values.
const (
	GatewayAuto       = "auto"
	GatewayInline     = "inline"
	GatewayBackground = "background"
)

// Concurrency is the default maximum number of concurrent subagents.
const Concurrency = 10

// Default worktree retention window and count for resumable subagents.
const (
	ResumeWindow  = 48 * time.Hour
	KeptResumable = 32
)

// Maximum prefix stagger duration and default automatic resume deadline.
const (
	MaxPrefixStagger      = 60 * time.Second
	DefaultResumeDeadline = 360 * time.Minute
)

// PickMethod is the picker ID for selecting a subagent execution method.
const PickMethod = "method"
