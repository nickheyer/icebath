package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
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
	ThinkingHidden      = toggle.FoldHidden
	ThinkingFolded      = toggle.FoldFolded
	ThinkingOpen        = toggle.FoldOpen
	Splash              = Key + ".splash"
	ClarifyTimeout      = Key + ".clarify_timeout"
	ImageInput          = Key + ".image_input_mode"
	ReplayImages        = Key + ".replay_recent_images"
	// The reply a turn ends with lists the edits of files that failed in it and were never made good
	FailedEdits = Key + ".file_mutation_verifier"
	// A reply that ends with no answer says why, such as the safety filter of the provider holding it back
	ExplainEndings = Key + ".explain_endings"
	// A line closes each reply in the terminal app with what the agent did, how long it took, its tokens and its cost
	TurnSummary = Key + ".turn_summary"
	// Efforts particular models think with over Reasoning effort, by the model's id as any of its spellings writes it
	ReasoningOverrides = Key + ".reasoning_overrides"
	// Models tried in turn when the main one fails, each provider:model with the provider named as in the profile
	Fallbacks = Key + ".fallback_providers"
	// Seconds within which a rate limited main model's limit must end for the session to stay on it rather than fall back
	FallbackStayPut = Key + ".fallback_min_switch_reset_seconds"
	// Waits a request to the model may take once every retry and fallback failed, each before it is tried again. The longest they take in
	// all, and in all for work nobody watches, such as a scheduled job or a subagent
	RecoveryTries      = Key + ".auto_recovery_cycles"
	RecoveryWait       = Key + ".auto_recovery_wait"
	RecoveryUnattended = Key + ".auto_recovery_unattended_wait"
	// What a message sent while the agent still works does, and what one written in a chat app does instead, as Enter while busy says
	// where it is empty
	BusyInputMode = Key + ".busy_input_mode"
	BusyChatMode  = Key + ".busy_chat_mode"
	// Speed tier the model is asked for: normal, fast (priority processing, Anthropic's fast mode), ultrafast, auto (fast for a while after
	// each message a user sends) or cold (the same on a session's first reply alone)
	ServiceTier = Key + ".service_tier"
	// How long auto and cold ask for the fast tier after the message that starts a reply, or after the user's last word during it
	FastWindow = Key + ".fast_auto_seconds"
	// Longest one run may take before the agent is told to wrap up, in seconds
	RunBudget = Key + ".run_budget_seconds"
	// Share of the step limit at which the agent is told to checkpoint its progress
	BudgetWarning = Key + ".budget_warning_ratio"
	// Longest a batch of tool calls run together, and one call run alone, may take, in seconds
	ToolBatchTimeout = Key + ".tool_timeouts.concurrent_batch"
	ToolCallTimeout  = Key + ".tool_timeouts.sequential_call"
	// Stops the agent when it repeats the same calls without progress, and sends back to work a reply that ends on a step it announced
	StallGuards = Key + ".stall_guards"
	// Whether a reply that only says what the agent will do is sent back to work: auto, always, never, or a list of parts of model names
	IntentAck = Key + ".intent_ack_continuation"
	// The guard of the retries of a reply with nothing in it, three times: once alone where one attempt costs the dollars of the threshold
	// or more, no more once the same request gave the same nothing twice
	EmptyGuard     = Key + ".empty_response_guard.enabled"
	EmptyThreshold = Key + ".empty_response_guard.cost_threshold_usd"
	// Short names for models, each giving a model and its provider
	Aliases = Key + ".aliases"
	// Slash commands of the user's own: a shell command run, or another command under a name of theirs
	QuickCommands = Key + ".quick_commands"
	// Turns a standing goal set with /goal may use before it pauses
	GoalsMaxTurns = Key + ".goals.max_turns"
	// The provider and the model the rules of a chat last held the chat's session to, a line each: kept by the session, so a model the
	// person picks in the chat afterwards holds until the rules name another
	ChatModel = Key + ".chat_model"
	// The model the user picked for their next reply alone, and once that reply took it up what the session held before: kept by the
	// session, so a pick not used yet outlasts a restart
	ModelOnce = Key + ".model_once"
	// /model changes the model of the profile, not only of the session, unless told the pick is the session's or the next reply's alone
	SaveSwitches = Key + ".save_model_switches"
)

// ContextFileWait is the default project file wait.
const ContextFileWait = 5 * time.Second

// Steps is the default step limit for a reply, above a subagent's, as a reply can be long work.
const Steps = 200

// ToolLimit is the default tool batch limit.
const ToolLimit = 7 * time.Minute

// AdviceTask is the helper task that runs a mixture's advisers.
const AdviceTask = "moa_reference"

// TraceFolder is the default mixture record folder, relative to the profile's folder.
const TraceFolder = "moa_traces"

// NeedsModel is the error detail of a message refused for want of a model.
// The terminal app then opens the Model step with the message kept.
const NeedsModel = "icebath.agent.NeedsModel"

// Kinds of a quick command: a shell command run, another slash command
const (
	QuickExec  = "exec"
	QuickAlias = "alias"
)

// Statuses of a standing goal
const (
	GoalActive  = "active"
	GoalPaused  = "paused"
	GoalDone    = "done"
	GoalCleared = "cleared"
)

// Helper model task that judges whether a goal is done and drafts completion contracts, and the setting of how long its answer may be
const (
	GoalJudgeTask      = "goal_judge"
	GoalJudgeMaxTokens = "max_tokens"
)

// Mixture of agents: models that each advise on the session before one model, the acting one, works on it with their advice
const (
	Mixtures = Key + ".moa"
	// Mixtures by name, each its acting model with its provider and effort, its advisers and how they are asked
	MixturePresets = Mixtures + ".presets"
	// Mixture /moa sends one message through
	MixtureDefault = Mixtures + ".default_preset"
	// Mixture every reply goes through, none for the session's own model
	MixtureActive = Mixtures + ".active_preset"
	// Private details hidden from what the mixture shows, and from what its acting model reads too
	MixturePrivacy = Mixtures + ".privacy_filter"
	// A record of each round of advice is written to the folder
	MixtureTraces   = Mixtures + ".save_traces"
	MixtureTraceDir = Mixtures + ".trace_dir"
)

// Fields of a mixture, below its name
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

// How often a mixture's advisers are asked, what it says of advisers that gave no advice, and what its privacy filter hides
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

// Name of the mixture made of the profile's own models before any is written
const DefaultMixture = "default"

// Guardrails of tool loops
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
	// What the session of a chat of a chat app is told besides, as the rules the profile keeps for that chat say: kept by the session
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
	// The instruction files of a folder the agent's work first enters are added after the result of the tool call that entered it
	SubdirectoryHints = PromptKey + ".subdirectory_hints"
)

// Values of coding_context
const (
	CodingAuto  = "auto"
	CodingFocus = "focus"
	CodingOn    = "on"
	CodingOff   = "off"
)

// Values of the guidance settings that automatic turns on while the session's record shows the model may announce actions without making them
const (
	GuidanceAuto   = "auto"
	GuidanceAlways = "always"
	GuidanceNever  = "never"
)

// Values of busy_input_mode
const (
	BusyQueue     = "queue"
	BusySteer     = "steer"
	BusyInterrupt = "interrupt"
)

// How the session windows of the terminal show their transcripts and status lines, which the switches of the app turn: the time beside each
// message, the room between parts, how much of the agent's work shows and which tool calls get a line, where the status line sits and the
// facts it says, and the battery among them. Kept once for every profile, so the section sits at the top beside the agent's, whose
// settings each profile keeps for itself
const (
	DisplayKey   = "agent_display"
	Timestamps   = DisplayKey + ".timestamps"
	Density      = DisplayKey + ".density"
	Detail       = DisplayKey + ".detail"
	ToolProgress = DisplayKey + ".tool_progress"
	StatusBar    = DisplayKey + ".status_bar"
	StatusFields = DisplayKey + ".status_fields"
	Battery      = DisplayKey + ".battery"
	// How the parts of a transcript fold, all of them and each on its own, whether reasoning shows whole, and how the times are written
	Folds         = DisplayKey + ".folds"
	Sections      = DisplayKey + ".sections"
	ReasoningFull = DisplayKey + ".reasoning_full"
	TimeFormat    = DisplayKey + ".time_format"
)

// Parts of a transcript that fold each on its own, by the names Sections takes: the tool calls, the subagents a reply runs, and what the
// agent is doing
const (
	PartTools     = "tools"
	PartSubagents = "subagents"
	PartActivity  = "activity"
)
