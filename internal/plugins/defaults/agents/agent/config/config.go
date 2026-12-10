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
	// A run's final reply lists the file edits that failed during the run and were never made good
	FailedEdits = Key + ".file_mutation_verifier"
	// A reply that ends without an answer says why, for example when the provider's safety filter held it back
	ExplainEndings = Key + ".explain_endings"
	// A line closes each reply in the terminal app: the agent's actions, the time they took, the tokens and the cost
	TurnSummary = Key + ".turn_summary"
	// Efforts particular models think with over Reasoning effort, by the model's id as any of its spellings writes it
	ReasoningOverrides = Key + ".reasoning_overrides"
	// Models tried in turn when the main one fails, each provider:model with the provider named as in the profile
	Fallbacks = Key + ".fallback_providers"
	// Seconds within which a rate limited main model's limit must end for the session to stay on it rather than fall back
	FallbackStayPut = Key + ".fallback_min_switch_reset_seconds"
	// Recovery after every retry and fallback failed: how many times a request to the model is tried again after a wait, the total wait, and
	// the total wait for unattended work such as a scheduled job or a subagent
	RecoveryTries      = Key + ".auto_recovery_cycles"
	RecoveryWait       = Key + ".auto_recovery_wait"
	RecoveryUnattended = Key + ".auto_recovery_unattended_wait"
	// How a message sent while the agent works is handled, and how a message from a chat app is handled, which follows Enter while busy
	// when left blank
	BusyInputMode = Key + ".busy_input_mode"
	BusyChatMode  = Key + ".busy_chat_mode"
	// Speed tier the model is asked for: normal, fast (priority processing, Anthropic's fast mode), ultrafast, auto (fast for a while after
	// each message a user sends) or cold (the same on a session's first reply alone)
	ServiceTier = Key + ".service_tier"
	// How long auto and cold ask for the fast tier after the message that starts a reply, or after the user's last word during it
	FastWindow = Key + ".fast_auto_seconds"
	// Time limit for one run in seconds, after which the agent is told to wrap up
	RunBudget = Key + ".run_budget_seconds"
	// Longest a turn may go without progress before the liveness watchdog stops it and stops renewing its lease, never for zero
	TurnLiveness = Key + ".turn_liveness.timeout_s"
	// How often the liveness watchdog checks a running turn for progress
	TurnLivenessPoll = Key + ".turn_liveness.poll_s"
	// Each model request is written to a file in the profile's logs folder before it is sent
	DumpRequests = Key + ".debug.dump_requests"
	// Repairs of blank messages within ten minutes after which the session is warned once, never for zero
	HealEscalation = Key + ".sanitizer_heal_escalation_threshold"
	// The notes a model writes between steps show in the transcript, otherwise they stay in its reasoning
	ShowCommentary = Key + ".show_commentary"
	// Background warnings stay out of the session windows, and so does the reply the agent gives to one
	QuietWarnings = Key + ".suppress_warning_notifications"
	// Share of the step limit at which the agent is told to checkpoint its progress
	BudgetWarning = Key + ".budget_warning_ratio"
	// Longest a batch of tool calls run together, and one call run alone, may take, in seconds
	ToolBatchTimeout = Key + ".tool_timeouts.concurrent_batch"
	ToolCallTimeout  = Key + ".tool_timeouts.sequential_call"
	// Stops the agent when it repeats the same calls without progress, and sends back to work a reply that ends on a step it announced
	StallGuards = Key + ".stall_guards"
	// Whether a reply that only says what the agent will do is sent back to work: auto, always, never, or a list of parts of model names
	IntentAck = Key + ".intent_ack_continuation"
	// Limits on retrying a blank reply, which is otherwise retried three times: one retry when an attempt costs the threshold in dollars or
	// more, and no retry after the same request came back blank twice
	EmptyGuard     = Key + ".empty_response_guard.enabled"
	EmptyThreshold = Key + ".empty_response_guard.cost_threshold_usd"
	// Short names for models, each giving a model and its provider
	Aliases = Key + ".aliases"
	// Custom slash commands: each runs a shell command, or another slash command under a new name
	QuickCommands = Key + ".quick_commands"
	// Turns a standing goal set with /goal may use before it pauses
	GoalsMaxTurns = Key + ".goals.max_turns"
	// The provider and the model that a chat's rules last set for the chat's session, one per line. The session keeps them, so a model
	// picked in the chat afterwards stays until the rules choose a different one
	ChatModel = Key + ".chat_model"
	// The model the user picked for the next reply only, and after that reply starts, the model the session used before. The session keeps
	// it, so a pick not used yet outlasts a restart
	ModelOnce = Key + ".model_once"
	// /model changes the profile's model, not only the session's model, unless the user says the pick is for this session or the next reply
	// only
	SaveSwitches = Key + ".save_model_switches"
)

// ContextFileWait is the default project file wait.
const ContextFileWait = 5 * time.Second

// ToolLimit is the default tool batch limit.
const ToolLimit = 7 * time.Minute

// AdviceTask is the helper task that runs a mixture's advisers.
const AdviceTask = "moa_reference"

// TraceFolder is the default mixture record folder, relative to the profile's folder.
const TraceFolder = "moa_traces"

// NeedsModel is the error detail sent when a message is refused because no model is set.
// The terminal app then opens the Model step and keeps the message.
const NeedsModel = "icebath.agent.NeedsModel"

// Error details sent when a message from the terminal app is refused because no route can take it: no provider is set up or connected,
// the provider needs a new sign-in, its accounts are out of credit, or it waits out a rate limit, with the reset time in the message
const (
	ProviderNotConfigured        = "icebath.agent.ProviderNotConfigured"
	ProviderCredentialsExhausted = "icebath.agent.ProviderCredentialsExhausted"
	ProviderRateLimited          = "icebath.agent.ProviderRateLimited"
	ProviderSignIn               = "icebath.agent.ProviderSignIn"
)

// Kinds of a quick command: a shell command run, another slash command
const (
	QuickExec  = "exec"
	QuickAlias = "alias"
)

// Status values for a standing goal
const (
	GoalActive  = "active"
	GoalPaused  = "paused"
	GoalDone    = "done"
	GoalCleared = "cleared"
)

// Helper model task that judges whether a goal is done and drafts completion contracts, and the setting that limits the length of its
// answer
const (
	GoalJudgeTask      = "goal_judge"
	GoalJudgeMaxTokens = "max_tokens"
)

// Mixtures: adviser models each advise on the session, then the acting model does the work with their advice
const (
	Mixtures = Key + ".moa"
	// Mixtures by name. Each sets an acting model with a provider and effort, the advisers, and how the advisers are asked
	MixturePresets = Mixtures + ".presets"
	// Mixture /moa sends one message through
	MixtureDefault = Mixtures + ".default_preset"
	// Mixture used for every reply, or blank to use the session model
	MixtureActive = Mixtures + ".active_preset"
	// Private details hidden from what the mixture shows, and from what its acting model reads too
	MixturePrivacy = Mixtures + ".privacy_filter"
	// Each round of advice is saved to a file in the folder
	MixtureTraces   = Mixtures + ".save_traces"
	MixtureTraceDir = Mixtures + ".trace_dir"
)

// Mixture fields, below the mixture name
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

// How often a mixture's advisers are asked, how it reports advisers that failed to answer, and what its privacy filter hides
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

// Name for the mixture built from the profile's models before any mixture is written
const DefaultMixture = "default"

// Tool loop guardrails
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
	// Extra instructions for a chat app session, from the rules the profile keeps for that chat. The session keeps them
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
	// Instruction files in a folder are added after the result from the first tool call that enters the folder
	SubdirectoryHints = PromptKey + ".subdirectory_hints"
)

// Values of coding_context
const (
	CodingAuto  = "auto"
	CodingFocus = "focus"
	CodingOn    = "on"
	CodingOff   = "off"
)

// Values of the guidance settings that automatic turns on while the session's record shows the model may announce actions without
// making them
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

// How session windows show transcripts and status lines, set by the app's switches: the time beside each message, the room between
// parts, how much of the agent's work shows and which tool calls get a line, where the status line sits and the facts it shows, and the
// battery among them. These settings are kept once for every profile, so the section sits at the top beside the agent section, and each
// profile keeps the agent settings for itself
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
