package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/pkg/display"
)

const (
	Key                 = "agent"
	Provider            = Key + ".provider"
	Model               = Key + ".model"
	ReasoningEffort     = Key + ".reasoning_effort"
	MaxTurns            = Key + ".max_turns"
	APIMaxRetries       = Key + ".api_max_retries"
	ContextFileMaxChars = Key + ".prompt.context_file_max_chars"
	Thinking            = Key + ".thinking"
	ThinkingHidden      = display.FoldHidden
	ThinkingFolded      = display.FoldFolded
	ThinkingOpen        = display.FoldOpen
	Splash              = Key + ".splash"
	ClarifyTimeout      = Key + ".clarify_timeout"
	ImageInput          = Key + ".image_input_mode"
	ReplayImages        = Key + ".replay_recent_images"
	// AttachStorage selects where files attached from outside the session folder are copied (AttachProfile or AttachWorkspace).
	AttachStorage   = Key + ".attachment_storage"
	AttachProfile   = "profile"
	AttachWorkspace = "workspace"
	// FailedEdits appends unresolved file edit failures to the final CLI reply.
	FailedEdits = Key + ".file_mutation_verifier"
	// ExplainEndings explains why a reply ended without an answer (e.g., safety filter).
	ExplainEndings = Key + ".explain_endings"
	// TurnSummary appends a summary line (actions, duration, tokens, cost) after each reply in the terminal app.
	TurnSummary = Key + ".turn_summary"
	// ReasoningOverrides maps model IDs to per-model reasoning effort overrides over ReasoningEffort.
	ReasoningOverrides = Key + ".reasoning_overrides"
	// Fallbacks lists fallback provider:model targets tried in order when the primary model fails.
	Fallbacks = Key + ".fallback_providers"
	// FallbackStayPut is the maximum rate-limit reset wait (seconds) before falling back to another model.
	FallbackStayPut = Key + ".fallback_min_switch_reset_seconds"
	// Recovery settings after retries and fallbacks fail: retry cycle count, total wait, and unattended wait.
	RecoveryTries      = Key + ".auto_recovery_cycles"
	RecoveryWait       = Key + ".auto_recovery_wait"
	RecoveryUnattended = Key + ".auto_recovery_unattended_wait"
	// Input handling while the agent is busy; BusyChatMode defaults to BusyInputMode when blank.
	BusyInputMode = Key + ".busy_input_mode"
	BusyChatMode  = Key + ".busy_chat_mode"
	// OrphanEndGrace is how long a terminal session whose last window vanished without closing it waits for one before it is ended.
	OrphanEndGrace = Key + ".orphan_end_grace"
	// ServiceTier selects the speed tier (normal, fast, ultrafast, auto, or cold).
	ServiceTier = Key + ".service_tier"
	// FastWindow sets how long auto and cold modes keep fast tier active after user activity.
	FastWindow = Key + ".fast_auto_seconds"
	// RunBudget sets the per-run time limit in seconds before prompting the agent to wrap up.
	RunBudget = Key + ".run_budget_seconds"
	// TurnLiveness is the stall timeout before stopping a turn and releasing its lease (0 disables).
	TurnLiveness = Key + ".turn_liveness.timeout_s"
	// TurnLivenessPoll sets how often the liveness watchdog checks a running turn for progress.
	TurnLivenessPoll = Key + ".turn_liveness.poll_s"
	// DumpRequests writes each outgoing model request to a file in the profile logs folder.
	DumpRequests = Key + ".debug.dump_requests"
	// HealEscalation is the 10-minute blank-message repair threshold before warning once (0 disables).
	HealEscalation = Key + ".sanitizer_heal_escalation_threshold"
	// ShowCommentary displays inter-step model notes in the transcript instead of keeping them in reasoning.
	ShowCommentary = Key + ".show_commentary"
	// QuietWarnings suppresses background warnings and their resulting replies from session windows.
	QuietWarnings = Key + ".suppress_warning_notifications"
	// BudgetWarning sets the step-limit fraction at which the agent is prompted to checkpoint progress.
	BudgetWarning = Key + ".budget_warning_ratio"
	// Tool timeouts in seconds for concurrent batches and individual sequential calls.
	ToolBatchTimeout = Key + ".tool_timeouts.concurrent_batch"
	ToolCallTimeout  = Key + ".tool_timeouts.sequential_call"
	// StallGuards enables detection of repeated no-progress tool calls and announced-intent-only replies.
	StallGuards = Key + ".stall_guards"
	// IntentAck controls continuation when a reply only announces intent (auto, always, never, or model substrings).
	IntentAck = Key + ".intent_ack_continuation"
	// Empty-reply retry limits: single retry above cost threshold, and stop after repeated identical blank responses.
	EmptyGuard     = Key + ".empty_response_guard.enabled"
	EmptyThreshold = Key + ".empty_response_guard.cost_threshold_usd"
	// Aliases maps model shortcut names to provider/model targets.
	Aliases = Key + ".aliases"
	// QuickCommands defines custom slash commands that execute shell commands or alias other slash commands.
	QuickCommands = Key + ".quick_commands"
	// GoalsMaxTurns sets how many turns a /goal session runs before pausing.
	GoalsMaxTurns = Key + ".goals.max_turns"
	// ChatModel stores the provider and model last selected by chat rules for a session.
	ChatModel = Key + ".chat_model"
	// ModelOnce stores a one-turn model override that reverts to the session model once started.
	ModelOnce = Key + ".model_once"
	// SaveSwitches persists /model selections to the profile default unless scoped to the session or next reply.
	SaveSwitches = Key + ".save_model_switches"
)

// ContextFileWait is the default project instruction file read timeout.
const ContextFileWait = 5 * time.Second

// ToolLimit is the default concurrent tool batch timeout.
const ToolLimit = 7 * time.Minute

// AdviceTask is the helper task name used by mixture advisers.
const AdviceTask = "moa_reference"

// TraceFolder is the default mixture trace folder relative to the profile directory.
const TraceFolder = "moa_traces"

// NeedsModel is the error detail code returned when no model is configured.
const NeedsModel = "icebath.agent.NeedsModel"

// Provider routing error detail codes returned when no provider route can serve a message.
const (
	ProviderNotConfigured        = "icebath.agent.ProviderNotConfigured"
	ProviderCredentialsExhausted = "icebath.agent.ProviderCredentialsExhausted"
	ProviderRateLimited          = "icebath.agent.ProviderRateLimited"
	ProviderSignIn               = "icebath.agent.ProviderSignIn"
)

// Quick command types.
const (
	QuickExec  = "exec"
	QuickAlias = "alias"
)

// Standing goal status values.
const (
	GoalActive  = "active"
	GoalPaused  = "paused"
	GoalDone    = "done"
	GoalCleared = "cleared"
)

// Goal-evaluation helper task name and max-tokens setting key.
const (
	GoalJudgeTask      = "goal_judge"
	GoalJudgeMaxTokens = "max_tokens"
)

// Mixture-of-agents configuration keys.
const (
	Mixtures = Key + ".moa"
	// MixturePresets maps preset names to acting model, adviser list, and fanout options.
	MixturePresets = Mixtures + ".presets"
	// MixtureDefault selects the default preset for /moa.
	MixtureDefault = Mixtures + ".default_preset"
	// MixtureActive selects the preset used for every reply, or "" for the session model.
	MixtureActive = Mixtures + ".active_preset"
	// MixturePrivacy controls redaction of private details in mixture display and prompts.
	MixturePrivacy = Mixtures + ".privacy_filter"
	// Mixture trace persistence settings.
	MixtureTraces   = Mixtures + ".save_traces"
	MixtureTraceDir = Mixtures + ".trace_dir"
)

// Mixture preset field keys.
const (
	MixModel        = "model"
	MixProvider     = "provider"
	MixEffort       = "reasoning_effort"
	MixAdvisers     = "reference_models"
	MixAdviceEffort = "reference_effort"
	MixEnabled      = "enabled"
	MixAdviceTemp   = "reference_temperature"
	MixActingTemp   = "aggregator_temperature"
	MixAdviceTime   = "reference_timeout"
	MixMissing      = "degraded_reference_policy"
	MixCadence      = "fanout"
	MixEvery        = "fanout_every"
)

// Mixture fanout cadence, degraded-adviser policy, and privacy filter values.
const (
	CadenceMessage = "user_turn"
	CadenceStep    = "per_iteration"
	CadenceEvery   = "every_n"
	MissingLoud    = "loud"
	MissingSilent  = "silent"
	PrivacyOff     = "off"
	PrivacyDisplay = "display"
	PrivacyFull    = "full"
)

// DefaultMixture is the name of the auto-generated default mixture preset.
const DefaultMixture = "default"

// Tool loop guardrail keys.
const (
	LoopKey                 = Key + ".tool_loop_guardrails"
	LoopWarnings            = LoopKey + ".warnings_enabled"
	LoopHardStop            = LoopKey + ".hard_stop_enabled"
	LoopUnattendedHardStop  = LoopKey + ".non_interactive_hard_stop_enabled"
	LoopWarnExactFailure    = LoopKey + ".warn_after.exact_failure"
	LoopWarnSameToolFailure = LoopKey + ".warn_after.same_tool_failure"
	LoopWarnNoProgress      = LoopKey + ".warn_after.idempotent_no_progress"
	LoopStopExactFailure    = LoopKey + ".hard_stop_after.exact_failure"
	LoopStopSameToolFailure = LoopKey + ".hard_stop_after.same_tool_failure"
	LoopStopNoProgress      = LoopKey + ".hard_stop_after.idempotent_no_progress"
	LoopMaxWebSearches      = LoopKey + ".loop_caps.max_web_searches"
	LoopMaxSubagents        = LoopKey + ".loop_caps.max_subagents"
)

const (
	PromptKey     = Key + ".prompt"
	Personality   = PromptKey + ".personality"
	Personalities = PromptKey + ".personalities"
	SystemPrompt  = PromptKey + ".system_prompt"
	// ChatInstructions stores per-session instructions injected by chat rules.
	ChatInstructions         = PromptKey + ".chat_instructions"
	CodingContext            = PromptKey + ".coding_context"
	CodingInstructions       = PromptKey + ".coding_instructions"
	ContextFileReadTimeout   = PromptKey + ".context_file_read_timeout"
	IgnoreRules              = PromptKey + ".ignore_rules"
	TaskCompletionGuidance   = PromptKey + ".task_completion_guidance"
	ParallelToolCallGuidance = PromptKey + ".parallel_tool_call_guidance"
	ToolUseEnforcement       = PromptKey + ".tool_use_enforcement"
	ExecutionGuidance        = PromptKey + ".execution_guidance"
	EnvironmentProbe         = PromptKey + ".environment_probe"
	PlatformHints            = PromptKey + ".platform_hints"
	PassSessionID            = PromptKey + ".pass_session_id"
	PrefillMessagesFile      = PromptKey + ".prefill_messages_file"
	// SubdirectoryHints injects folder instruction files after the first tool result entering a folder.
	SubdirectoryHints = PromptKey + ".subdirectory_hints"
)

// Coding context modes.
const (
	CodingAuto  = "auto"
	CodingFocus = "focus"
	CodingOn    = "on"
	CodingOff   = "off"
)

// Guidance mode values; automatic enables guidance when history suggests intent-only replies.
const (
	GuidanceAuto   = "auto"
	GuidanceAlways = "always"
	GuidanceNever  = "never"
)

// Busy input handling modes.
const (
	BusyQueue     = "queue"
	BusySteer     = "steer"
	BusyInterrupt = "interrupt"
)

// Global display settings shared across all profiles.
const (
	DisplayKey   = "agent_display"
	Timestamps   = DisplayKey + ".timestamps"
	Density      = DisplayKey + ".density"
	Detail       = DisplayKey + ".detail"
	ToolProgress = DisplayKey + ".tool_progress"
	FocusView    = DisplayKey + ".focus_view"
	FocusSaved   = DisplayKey + ".focus_saved_tool_progress"
	StatusBar    = DisplayKey + ".status_bar"
	StatusFields = DisplayKey + ".status_fields"
	Battery      = DisplayKey + ".battery"
	// Transcript folding, full-reasoning display, and timestamp formatting keys.
	Folds         = DisplayKey + ".folds"
	Sections      = DisplayKey + ".sections"
	ReasoningFull = DisplayKey + ".reasoning_full"
	TimeFormat    = DisplayKey + ".time_format"
)

// Foldable transcript section names used by Sections.
const (
	PartTools     = "tools"
	PartSubagents = "subagents"
	PartActivity  = "activity"
)
