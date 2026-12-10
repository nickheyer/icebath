package config

import "time"

const (
	Key = "delegation"
	// Backend that routes each task to where its subagent runs, and the settings of each backend by its name
	Backend  = Key + ".backend"
	Backends = Key + ".backends"
	// Where subagents run when the default backend routes them: provider of the profile by its id, model, extra request fields, how hard
	// they think, how fast the provider serves them and the models they fall back to
	Model            = Key + ".model"
	Provider         = Key + ".provider"
	RequestOverrides = Key + ".request_overrides"
	ReasoningEffort  = Key + ".reasoning_effort"
	ServiceTier      = Key + ".service_tier"
	Fallbacks        = Key + ".fallback_providers"
	// FallbackSource picks the fallback models subagents try.
	FallbackSource = Key + ".fallback_source"
	// How many run at once, how deep they nest, how many turns each takes and how many one one-shot session may start
	MaxConcurrent      = Key + ".max_concurrent_children"
	MaxSpawnDepth      = Key + ".max_spawn_depth"
	MaxIterations      = Key + ".max_iterations"
	OneshotMaxChildren = Key + ".oneshot_max_children"
	// Longest the other subagents of a call wait for the first one's reply to begin, so that they read the prompt cache it wrote
	PrefixStagger = Key + ".prefix_stagger_seconds"
	// Seconds a subagent may sit without any progress before it is stopped
	ChildTimeout = Key + ".child_timeout_seconds"
	// How long a stopped subagent can be continued with its worktree kept, and how many such subagents of a profile keep their worktree
	ResumableTTL = Key + ".resumable_ttl_hours"
	MaxResumable = Key + ".max_resumable"
	// Stopped subagents are continued without a person once their limit lifts or icebath restarts, until the deadline after the first stop
	AutoResume         = Key + ".auto_resume"
	AutoResumeDeadline = Key + ".auto_resume_deadline_minutes"
	// Tokens at which a subagent compresses its session, below the share of the window its main model would compress at
	CompressionThreshold = Key + ".compression_threshold_tokens"
	// Longest report of a subagent handed back whole, the rest saved to a file
	MaxSummaryChars = Key + ".max_summary_chars"
	// Whether the sessions of chat apps wait for their subagents inside the turn, and whether background ones report one by one
	GatewayMode            = Key + ".gateway_mode"
	IndependentCompletions = Key + ".independent_completions"
	// Each subagent in a git worktree of its own
	WorktreeIsolation = Key + ".worktree_isolation"
	// Subagents narrowed to some toolsets keep the parent's MCP servers
	InheritMCPToolsets = Key + ".inherit_mcp_toolsets"
	// Risky commands of subagents run without asking, otherwise they are refused
	SubagentAutoApprove = Key + ".subagent_auto_approve"
	// The parent hears of the background processes its subagents start
	SurfaceChildProcessNotifications = Key + ".surface_child_process_notifications"
)

// Values of fallback_source
const (
	FallbacksSession = "session"
	FallbacksThese   = "these"
	FallbacksNone    = "none"
)

// Values of gateway_mode
const (
	GatewayAuto       = "auto"
	GatewayInline     = "inline"
	GatewayBackground = "background"
)

// Concurrency is how many subagents one call runs at once by default.
const Concurrency = 10

// ResumeWindow is how long a stopped subagent can be continued by default, and KeptResumable how many of them keep their worktree.
const (
	ResumeWindow  = 48 * time.Hour
	KeptResumable = 32
)

// MaxPrefixStagger is the longest PrefixStagger may be, and DefaultResumeDeadline how long after the first stop a subagent is resumed
// automatically by default
const (
	MaxPrefixStagger      = 60 * time.Second
	DefaultResumeDeadline = 360 * time.Minute
)

// Kind of thing Method names, a way subagents are run, by the name the Subagents page registers its picker under: the methods that can run,
// each opening its own settings
const PickMethod = "method"
