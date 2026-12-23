package hooks

import (
	"cmp"
	"context"
	"math/big"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Turn identifies the active session, task, turn, API request, platform, and working directory for hook invocations.
type Turn struct {
	Session  string
	Task     string
	ID       string
	Request  string
	Platform string
	Cwd      string
	// Helper task name for auxiliary model requests (such as title_generation), or empty for primary turns.
	Helper string
	// Data use restrictions applied to content sent to the model so far, such as zero_retention.
	DataUse []string
	// Detached side agent running the turn (such as a background fork or a side question), or empty for a session's own turn.
	Fork string
	// Unattended run the turn acts for, such as a scheduled job's run, or nil outside any run. Tool hook payloads carry it as Call.Run.
	Run *Run
}

type turnKey struct{}

type callKey struct{}

// WithTurn attaches turn metadata to ctx.
func WithTurn(ctx context.Context, turn Turn) context.Context {
	return context.WithValue(ctx, turnKey{}, turn)
}

// TurnOf returns the Turn attached to ctx, or a zero value outside a turn.
func TurnOf(ctx context.Context) Turn {
	turn, _ := ctx.Value(turnKey{}).(Turn)
	return turn
}

// backgroundWaitKey carries the background wait of a turn no person asked for (WithBackgroundWait).
type backgroundWaitKey struct{}

// WithBackgroundWait marks ctx as the context of a turn no person asked for, such as one a message an integration injected started.
// Before such a turn supersedes the session's background work (an extension's fork, a memory review of the session), the work already
// running may finish until ends is closed: a person's input reached the session, the turn's bounded wait ran out, the turn was
// stopped, or icebath stops.
func WithBackgroundWait(ctx context.Context, ends <-chan struct{}) context.Context {
	return context.WithValue(ctx, backgroundWaitKey{}, ends)
}

// BackgroundWait returns the channel that ends the background wait of the turn ctx belongs to, and false for a turn that supersedes
// the session's background work at once, such as a person's.
func BackgroundWait(ctx context.Context) (<-chan struct{}, bool) {
	ends, ok := ctx.Value(backgroundWaitKey{}).(<-chan struct{})
	return ends, ok
}

// backgroundWaitingKey carries how a turn shows that it waits for the session's background work (WithBackgroundWaiting).
type backgroundWaitingKey struct{}

// WithBackgroundWaiting attaches to the context of a turn with a background wait (WithBackgroundWait) the function a hook calls while it
// waits for the session's background work. The function shows the session what the turn waits for and counts the wait as the turn's
// work, so neither the liveness watchdog nor a chat waiting behind the reply takes it for a stall, until the function it returns runs.
func WithBackgroundWaiting(ctx context.Context, waiting func(what string) (done func())) context.Context {
	return context.WithValue(ctx, backgroundWaitingKey{}, waiting)
}

// BackgroundWaiting returns the function a hook calls while it waits for the session's background work (WithBackgroundWaiting). A turn
// that carries none gets a function that shows nothing.
func BackgroundWaiting(ctx context.Context) func(what string) (done func()) {
	if waiting, ok := ctx.Value(backgroundWaitingKey{}).(func(string) func()); ok && waiting != nil {
		return waiting
	}
	return func(string) func() { return func() {} }
}

// WithCall attaches the active tool call ID to ctx.
func WithCall(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, callKey{}, id)
}

// CallOf returns the active tool call ID from ctx, or empty outside a tool call.
func CallOf(ctx context.Context) string {
	id, _ := ctx.Value(callKey{}).(string)
	return id
}

type boardTaskKey struct{}

// WithBoardTask attaches the active kanban task ID to ctx.
func WithBoardTask(ctx context.Context, task string) context.Context {
	return context.WithValue(ctx, boardTaskKey{}, task)
}

// BoardTaskOf returns the active kanban task ID from ctx, or empty outside a board worker.
func BoardTaskOf(ctx context.Context) string {
	task, _ := ctx.Value(boardTaskKey{}).(string)
	return task
}

type messageKey struct{}

// WithMessage attaches the user message that started the active turn to ctx, so tools can see what it already carries.
func WithMessage(ctx context.Context, message *sessionsv1.Message) context.Context {
	return context.WithValue(ctx, messageKey{}, message)
}

// MessageOf returns the user message that started the active turn, or nil outside a user turn.
func MessageOf(ctx context.Context) *sessionsv1.Message {
	message, _ := ctx.Value(messageKey{}).(*sessionsv1.Message)
	return message
}

// Call identifies a tool invocation for tool hook payloads.
type Call struct {
	Tool    string         `json:"tool_name"`
	Args    map[string]any `json:"args"`
	Task    string         `json:"task_id"`
	Session string         `json:"session_id"`
	ID      string         `json:"tool_call_id"`
	Turn    string         `json:"turn_id"`
	Request string         `json:"api_request_id"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
	// Unattended run the call acts for, such as a scheduled job's run, or nil outside any run.
	Run *Run `json:"run,omitempty"`
}

// Run identifies the unattended run a tool call acts for, such as a scheduled job's run, with the delivery targets frozen when it fired.
type Run struct {
	ID     string `json:"execution_id"`
	Source string `json:"source"`
	Origin string `json:"origin"`
	Title  string `json:"title"`
	// Profile the run belongs to
	Profile string `json:"profile"`
	// Scheduled instant and start time in RFC 3339 UTC, empty when unknown
	Occurrence string `json:"scheduled_instant,omitempty"`
	Started    string `json:"started_at,omitempty"`
	// Chat apps the run delivers to as they stood when it began, lowercased and once each, and none for local delivery
	Kinds []string `json:"delivery_platforms"`
}

func (c Call) call() string { return cmp.Or(c.ID, c.Turn) }

// ToolCall is emitted before a tool executes, allowing hooks to block, modify, or request approval.
type ToolCall struct {
	Call
	Trace []any `json:"middleware_trace"`
}

func (ToolCall) Point() string { return PreToolCall }

// Outcome summarizes a completed tool call.
type Outcome struct {
	Call
	Result string `json:"result"`
	// Execution duration in milliseconds.
	Duration int64 `json:"duration_ms"`
	// Outcome status: "ok", "error", or "blocked".
	Status string `json:"status"`
	// Error category ("tool_error" or "plugin_block") and message, or nil on success.
	ErrorType    *string `json:"error_type"`
	ErrorMessage *string `json:"error_message"`
}

// ToolDone is emitted after a tool call finishes.
type ToolDone struct {
	Outcome
	Trace []any `json:"middleware_trace"`
}

func (ToolDone) Point() string { return PostToolCall }

// ToolResult allows hooks to replace a tool's output before the model sees it.
type ToolResult struct {
	Outcome
}

func (ToolResult) Point() string { return TransformToolResult }

// TerminalOutput allows hooks to replace command output before truncation and model delivery.
type TerminalOutput struct {
	Command string `json:"command"`
	Output  string `json:"output"`
	// Exit code, or nil while a background process is still running.
	ReturnCode *int   `json:"returncode"`
	Task       string `json:"task_id"`
	// Execution environment type, or empty for background processes.
	Backend string `json:"env_type"`
	ID      string `json:"tool_call_id"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

func (TerminalOutput) Point() string { return TransformTerminalOutput }

func (t TerminalOutput) call() string { return t.ID }

// Prompt is emitted before a user message starts a turn, allowing hooks to block it or inject context.
type Prompt struct {
	Session string `json:"session_id"`
	Task    string `json:"task_id"`
	Turn    string `json:"turn_id"`
	// Raw user message text.
	Message string `json:"user_message"`
	// Conversation messages ending with the current user message.
	History []map[string]any `json:"conversation_history"`
	First   bool             `json:"is_first_turn"`
	Model   string           `json:"model"`
	// Surface hosting the session.
	Platform string `json:"platform"`
	// Parent session ID for delegated subagents, or nil for top-level sessions.
	Parent *string `json:"parent_session_id"`
	// Platform sender ID on messaging platforms, or nil elsewhere.
	Sender *string `json:"sender_id"`
	// Sender display name and whether the sender is another bot.
	SenderName string `json:"sender_name,omitempty"`
	SenderBot  bool   `json:"sender_is_bot,omitempty"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
	// Deferred callbacks queued via Cleared until all pre_llm_call hooks pass, nil outside PreLLMCall.
	cleared *clearance
}

func (Prompt) Point() string { return PreLLMCall }

func (p Prompt) call() string { return p.Turn }

// Cleared queues work to run only after all pre_llm_call hooks allow the message, dropping it if any hook blocks.
// Callbacks added after hook dispatch finishes (such as by a timed-out hook) or outside PreLLMCall are ignored.
func (p Prompt) Cleared(work func(ctx context.Context) *Result) {
	c := p.cleared
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.work = append(c.work, work)
	}
}

// clearance stores deferred pre_llm_call callbacks in registration order.
type clearance struct {
	mu     sync.Mutex
	closed bool
	work   []func(ctx context.Context) *Result
}

// close seals the queue after hook dispatch and returns queued callbacks.
func (c *clearance) close() []func(ctx context.Context) *Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return c.work
}

// Reply is emitted before delivering a turn's response, allowing hooks to replace it.
type Reply struct {
	Text     string `json:"response_text"`
	Session  string `json:"session_id"`
	Model    string `json:"model"`
	Platform string `json:"platform"`
	Turn     string `json:"turn_id"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

func (Reply) Point() string { return TransformLLMOutput }

func (r Reply) call() string { return r.Turn }

// Answered is emitted after a turn completes with the user message and assistant response.
type Answered struct {
	Session  string           `json:"session_id"`
	Task     string           `json:"task_id"`
	Turn     string           `json:"turn_id"`
	Message  string           `json:"user_message"`
	Response string           `json:"assistant_response"`
	History  []map[string]any `json:"conversation_history"`
	Model    string           `json:"model"`
	// Provider backing the model that produced the final response.
	Provider string `json:"provider"`
	Platform string `json:"platform"`
	// Side-question lease token available to consented plugins, or nil when unavailable.
	Token *string `json:"side_question_token"`
	// Self-learning review cadence counters at turn end, or nil when untracked.
	Review *ReviewSignals `json:"review_signals"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

func (Answered) Point() string { return PostLLMCall }

func (a Answered) call() string { return a.Turn }

// apart clones mutable pointer fields so each callback receives an isolated copy.
func (a Answered) apart() Event {
	if a.Review != nil {
		review := *a.Review
		a.Review = &review
	}
	return a
}

// parted is implemented by events that clone pointer fields per callback.
type parted interface {
	apart() Event
}

// ReviewSignals tracks tool-iteration and user-turn counters for skill and memory reviews.
type ReviewSignals struct {
	SkillIterations int  `json:"tool_iterations_since_skill_review"`
	MemoryTurns     int  `json:"user_turns_since_memory_review"`
	SkillDue        bool `json:"skill_review_due"`
	MemoryDue       bool `json:"memory_review_due"`
	Background      bool `json:"background_review_enabled"`
	SkillEvery      int  `json:"skill_nudge_interval"`
	MemoryEvery     int  `json:"memory_nudge_interval"`
}

// PlatformEvent is emitted for non-message gateway events (such as reactions) from admitted senders.
type PlatformEvent struct {
	Platform string         `json:"platform"`
	Kind     string         `json:"event_type"`
	Payload  map[string]any `json:"payload"`
}

func (PlatformEvent) Point() string { return GatewayPlatformEvent }

// GatewayStarted is emitted when the gateway begins connecting configured platforms for a profile.
type GatewayStarted struct {
	Platforms []string `json:"platforms"`
	Profile   string   `json:"profile_name"`
}

func (GatewayStarted) Point() string { return GatewayStartup }

// Stream identifies an active streamed response.
type Stream struct {
	Turn string `json:"turn_id"`
	// Number of model calls in this turn so far.
	Iteration int    `json:"iteration"`
	Session   string `json:"session_id"`
	Model     string `json:"model"`
	Provider  string `json:"provider"`
	Surface   string `json:"surface"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

// Started is emitted when a response begins streaming.
type Started struct {
	Stream
}

func (Started) Point() string { return StreamStart }

// Delta is emitted for each streamed text or reasoning chunk (when hooks.stream_reasoning is enabled).
type Delta struct {
	Stream
	Text string `json:"delta"`
	// Chunk kind: "text" or "reasoning".
	Kind string `json:"kind"`
}

func (Delta) Point() string { return StreamDelta }

// Ended is emitted when a streamed response finishes.
type Ended struct {
	Stream
	Text     string `json:"final_text"`
	Finished bool   `json:"finished"`
	// Error reason if streaming ended early, or nil on normal completion.
	Error *string `json:"error"`
}

func (Ended) Point() string { return StreamEnd }

// Interim is emitted for intermediate assistant text sent between tool calls.
type Interim struct {
	Stream
	Text string `json:"text"`
	// Whether this text was already delivered via streaming.
	Streamed bool `json:"already_streamed"`
}

func (Interim) Point() string { return InterimMessage }

// Verify is emitted before a coding turn completes, allowing hooks to request additional checks.
type Verify struct {
	Session  string `json:"session_id"`
	Platform string `json:"platform"`
	Model    string `json:"model"`
	// Whether the session is actively working on code.
	Coding bool `json:"coding"`
	// Number of verification follow-ups requested by hooks so far.
	Attempt int    `json:"attempt"`
	Final   string `json:"final_response"`
	// File paths modified during the turn.
	Changed []string `json:"changed_paths"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

func (Verify) Point() string { return PreVerify }

// Request identifies a model API request.
type Request struct {
	Task     string `json:"task_id"`
	Turn     string `json:"turn_id"`
	ID       string `json:"api_request_id"`
	Session  string `json:"session_id"`
	Platform string `json:"platform"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	// Provider base URL as configured, preserving ${NAME} placeholders.
	BaseURL string `json:"base_url"`
	Mode    string `json:"api_mode"`
	// Cumulative model call count in this turn, including this call.
	Count int `json:"api_call_count"`
	// Request start timestamp in Unix seconds.
	Started float64 `json:"started_at"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

func (r Request) call() string { return r.Turn }

// APIRequest is emitted before sending a model API request.
type APIRequest struct {
	Request
	Message  string           `json:"user_message"`
	History  []map[string]any `json:"conversation_history"`
	Retries  int              `json:"retry_count"`
	Messages []map[string]any `json:"request_messages"`
	System   string           `json:"system_prompt"`
	// Request message, tool, approximate input token, and character counts.
	MessageCount int `json:"message_count"`
	ToolCount    int `json:"tool_count"`
	Tokens       int `json:"approx_input_tokens"`
	Chars        int `json:"request_char_count"`
	// Configured output token limit, or nil to use the provider default.
	MaxTokens *int  `json:"max_tokens"`
	Trace     []any `json:"middleware_trace"`
	// Body is the sanitized request payload, bounded by hooks.payload_max_chars.
	Body any `json:"request"`
	// Request parameters such as temperature, max_tokens, reasoning_effort, response_format, and extra body fields.
	Parameters map[string]any `json:"model_parameters"`
	// In-process message slice including media parts, excluded from JSON serialization.
	Sent []*sessionsv1.Message `json:"-"`
}

func (APIRequest) Point() string { return PreAPIRequest }

// Cost records itemized USD pricing for a model API call.
type Cost struct {
	// Total call cost in USD, or nil when pricing is unknown.
	Total *float64 `json:"total_usd"`
	// Per-component USD costs: input, output, cache_read, cache_write, and request.
	Parts map[string]float64 `json:"parts,omitempty"`
	// Pricing status ("estimated", "included", or "unknown") and price source.
	Status string `json:"status"`
	Source string `json:"source"`
}

// Priced converts rational USD cost values into a Cost struct.
func Priced(total *big.Rat, parts map[string]*big.Rat, status, source string) *Cost {
	out := &Cost{Status: status, Source: source}
	if total != nil {
		amount, _ := total.Float64()
		out.Total = &amount
	}
	for name, part := range parts {
		if part == nil {
			continue
		}
		if out.Parts == nil {
			out.Parts = map[string]float64{}
		}
		out.Parts[name], _ = part.Float64()
	}
	return out
}

// Usage records token counts reported for a model call.
type Usage struct {
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
	CacheRead  int64 `json:"cache_read_tokens"`
	CacheWrite int64 `json:"cache_write_tokens"`
	Reasoning  int64 `json:"reasoning_tokens"`
	Requests   int64 `json:"request_count"`
	Prompt     int64 `json:"prompt_tokens"`
	Total      int64 `json:"total_tokens"`
}

// APIResponse is emitted after a model API request succeeds.
type APIResponse struct {
	Request
	// Request duration in seconds, plus end and first-chunk timestamps in Unix seconds.
	Duration  float64  `json:"api_duration"`
	Finished  float64  `json:"ended_at"`
	FirstAt   *float64 `json:"first_chunk_at"`
	Finish    *string  `json:"finish_reason"`
	Messages  int      `json:"message_count"`
	Answering string   `json:"response_model"`
	// Body is the sanitized response payload, bounded by hooks.payload_max_chars.
	Body  any    `json:"response"`
	Usage *Usage `json:"usage"`
	// Model context window size in tokens, or nil when unknown.
	Window    *int           `json:"context_length"`
	Assistant map[string]any `json:"assistant_message"`
	Chars     int            `json:"assistant_content_chars"`
	ToolCalls int            `json:"assistant_tool_call_count"`
	// Mixture-of-agents reference model outputs, or nil for single-model requests.
	References any `json:"moa_references"`
	// Estimated call cost, or nil when token usage is unavailable.
	Cost *Cost `json:"cost"`
}

func (APIResponse) Point() string { return PostAPIRequest }

// Failure describes a model API error.
type Failure struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// APIError is emitted when a model API request fails.
type APIError struct {
	Request
	Duration float64 `json:"api_duration"`
	Finished float64 `json:"ended_at"`
	Status   *int    `json:"status_code"`
	Retries  int     `json:"retry_count"`
	// Retry budget, retryability flag, and classified failure reason.
	MaxRetries int     `json:"max_retries"`
	Retryable  bool    `json:"retryable"`
	Reason     *string `json:"reason"`
	Error      Failure `json:"error"`
	Body       any     `json:"request"`
}

func (APIError) Point() string { return APIRequestError }

// Auxiliary identifies an auxiliary model request.
type Auxiliary struct {
	Session  string `json:"session_id"`
	Task     string `json:"task_id"`
	Turn     string `json:"turn_id"`
	Platform string `json:"platform"`
	// Auxiliary task name, such as title_generation.
	Job      string `json:"aux_task"`
	ID       string `json:"api_request_id"`
	Retries  int    `json:"retry_count"`
	Count    int    `json:"api_call_count"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	// Provider base URL as configured, preserving ${NAME} placeholders.
	BaseURL  string  `json:"base_url"`
	Mode     string  `json:"api_mode"`
	Streamed bool    `json:"streaming"`
	Started  float64 `json:"started_at"`
	Messages int     `json:"message_count"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

func (a Auxiliary) call() string { return a.Turn }

// AuxRequest is emitted before sending an auxiliary model request.
type AuxRequest struct {
	Auxiliary
	Sent      []map[string]any `json:"request_messages"`
	System    string           `json:"system_prompt"`
	Tools     int              `json:"tool_count"`
	Tokens    int              `json:"approx_input_tokens"`
	Chars     int              `json:"request_char_count"`
	MaxTokens *int             `json:"max_tokens"`
	Body      any              `json:"request"`
}

func (AuxRequest) Point() string { return PreAuxiliaryCall }

// AuxResponse is emitted after an auxiliary model request succeeds or fails.
type AuxResponse struct {
	Auxiliary
	Finished float64 `json:"ended_at"`
	Duration float64 `json:"api_duration"`
	// Error message and category, or nil on success.
	Error     *string `json:"error"`
	ErrorType *string `json:"error_type"`
	Finish    *string `json:"finish_reason"`
	Answering *string `json:"response_model"`
	Usage     *Usage  `json:"usage"`
	Body      any     `json:"response"`
	Chars     int     `json:"assistant_content_chars"`
	ToolCalls int     `json:"assistant_tool_call_count"`
	// Estimated call cost, or nil on failure or missing token usage.
	Cost *Cost `json:"cost"`
}

func (AuxResponse) Point() string { return PostAuxiliaryCall }

// Classify is emitted on API failure so plugins can override error classification.
type Classify struct {
	Provider string         `json:"provider"`
	Model    string         `json:"model"`
	Status   *int           `json:"status_code"`
	Type     string         `json:"error_type"`
	Code     string         `json:"error_code"`
	Message  string         `json:"error_message"`
	Body     map[string]any `json:"error_body"`
	Error    string         `json:"error"`
	Tokens   int            `json:"approx_tokens"`
	Window   int            `json:"context_length"`
	Count    int            `json:"num_messages"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

func (Classify) Point() string { return TransformAPIErrorClassification }

// Classification contains a plugin's error classification override.
type Classification struct {
	// Canonical failure reason.
	Reason string
	// Recovery action overrides, or nil to use default agent behavior.
	Retryable, Compress, Rotate, Fallback *bool
	// Message is the text shown to the user.
	Message string
	Context map[string]any
}

// SessionStarted is emitted when a session initializes its first system prompt.
type SessionStarted struct {
	Session  string `json:"session_id"`
	Model    string `json:"model"`
	Platform string `json:"platform"`
}

func (SessionStarted) Point() string { return SessionStart }

// SessionOpened is emitted when a client attaches to a local session it was not attached to: once per open, never for a reconnect
// or for another stream of a client already attached. The session's next turn waits for it, within a bound, so plugins see the open
// before the model does. on_session_start stays the first-turn hook.
type SessionOpened struct {
	Session  string `json:"session_id"`
	Platform string `json:"platform"`
	// "create" while the session has no messages, else "resume".
	Reason string `json:"reason"`
}

func (SessionOpened) Point() string { return SessionOpen }

// TurnEnded is emitted when a session turn finishes, fails, or is interrupted.
type TurnEnded struct {
	Session     string `json:"session_id"`
	Task        string `json:"task_id"`
	Turn        string `json:"turn_id"`
	Completed   bool   `json:"completed"`
	Failed      bool   `json:"failed"`
	Interrupted bool   `json:"interrupted"`
	// Turn exit reason, such as text_response(stop).
	Reason   string `json:"turn_exit_reason"`
	Model    string `json:"model"`
	Platform string `json:"platform"`
}

func (TurnEnded) Point() string { return SessionEnd }

func (t TurnEnded) call() string { return t.Turn }

// Finalized is emitted when a session is permanently closed. Hooks may return user messages.
type Finalized struct {
	Session  string `json:"session_id"`
	Platform string `json:"platform"`
	// Closure reason: "shutdown", "new_session", or store eviction.
	Reason string `json:"reason"`
	// Previous and replacement session IDs when resetting a session.
	Old *string `json:"old_session_id,omitempty"`
	New *string `json:"new_session_id,omitempty"`
}

func (Finalized) Point() string { return SessionFinalize }

// Reset is emitted when a client switches from an old session to a new one.
type Reset struct {
	Session  *string `json:"session_id"`
	Reason   string  `json:"reason"`
	Platform string  `json:"platform"`
	Old      *string `json:"old_session_id"`
	New      *string `json:"new_session_id"`
}

func (Reset) Point() string { return SessionReset }

// SessionMoved is emitted when a session changes its working directory (via /cd, project switch, worktree, or extension).
type SessionMoved struct {
	Session string `json:"session_id"`
	From    string `json:"from"`
	To      string `json:"cwd"`
	// Current git branch, repository root, and project ID/title, or empty if unavailable.
	Branch  string `json:"git_branch,omitempty"`
	Root    string `json:"git_root,omitempty"`
	Project string `json:"project_id,omitempty"`
	Title   string `json:"project,omitempty"`
}

func (SessionMoved) Point() string { return SessionMove }

// Deleted is emitted when one or more sessions are removed from storage.
type Deleted struct {
	Session string `json:"session_id"`
	// Deletion reason: "delete", "prune", "archive", or "empty_sweep".
	Reason  string  `json:"reason"`
	Profile *string `json:"profile"`
	// All deleted session IDs when multiple sessions were removed.
	IDs []string `json:"deleted_ids,omitempty"`
}

func (Deleted) Point() string { return SessionDelete }

// Skill is emitted on skill usage and lifecycle state transitions.
type Skill struct {
	// Lifecycle action such as loaded, viewed, patched, created, installed, or archived.
	Action string `json:"action"`
	Name   string `json:"skill_name"`
	// Skill origin: "bundled", "installed", "agent_created", "external", "local", or "unknown".
	Provenance string `json:"provenance"`
	Task       string `json:"task_id"`
	Session    string `json:"session_id"`
	Uses       any    `json:"use_count"`
	Reused     any    `json:"reused"`
	Patched    any    `json:"reuse_after_patch"`
}

func (Skill) Point() string { return SkillLifecycle }

// SubagentStarted is emitted before a delegated subagent begins running.
type SubagentStarted struct {
	Parent       *string `json:"parent_session_id"`
	ParentTurn   string  `json:"parent_turn_id"`
	ParentAgent  *string `json:"parent_subagent_id"`
	ChildSession *string `json:"child_session_id"`
	ChildAgent   string  `json:"child_subagent_id"`
	Role         string  `json:"child_role"`
	Goal         string  `json:"child_goal"`
	// Zero-based position of the subagent's task in its delegation batch, the batch size, and the batch's delegation ID.
	Index      int    `json:"task_index"`
	Count      int    `json:"task_count"`
	Delegation string `json:"delegation_id,omitempty"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

func (SubagentStarted) Point() string { return SubagentStart }

// Step summarizes a single tool call executed by a subagent.
type Step struct {
	Tool string `json:"tool_name"`
	// Tool input argument names, paths, and target addresses.
	Input  map[string]any `json:"tool_input"`
	In     int            `json:"input_bytes"`
	Out    *int           `json:"output_bytes"`
	Status string         `json:"status"`
}

// SubagentProgressed is emitted as a subagent starts each tool call.
type SubagentProgressed struct {
	Parent       *string `json:"parent_session_id"`
	ChildSession *string `json:"child_session_id"`
	ChildAgent   string  `json:"child_subagent_id"`
	// Title of the tool and the subject of the call.
	Tool    string `json:"tool_name"`
	Subject string `json:"subject"`
	// Number of tool calls started so far.
	Calls int `json:"tool_calls"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

func (SubagentProgressed) Point() string { return SubagentProgress }

// SubagentStopped is emitted when a subagent completes, fails, times out, or is interrupted.
type SubagentStopped struct {
	Parent       *string `json:"parent_session_id"`
	ParentTurn   string  `json:"parent_turn_id"`
	ChildSession *string `json:"child_session_id"`
	ChildAgent   string  `json:"child_subagent_id"`
	Role         *string `json:"child_role"`
	// Goal prompt assigned to the subagent.
	Goal     string  `json:"child_goal"`
	Summary  *string `json:"child_summary"`
	Status   string  `json:"child_status"`
	Steps    []Step  `json:"tool_call_history"`
	Duration int64   `json:"duration_ms"`
	// Zero-based position of the subagent's task in its delegation batch, the batch size, and the batch's delegation ID.
	Index      int    `json:"task_index"`
	Count      int    `json:"task_count"`
	Delegation string `json:"delegation_id,omitempty"`
	// Classified reason a failed subagent ended, such as rate_limited, or empty when it did not fail.
	Failure string `json:"failure_reason,omitempty"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

func (SubagentStopped) Point() string { return SubagentStop }

// Approval is emitted before requesting command approval from a user or reviewer.
type Approval struct {
	Command     string   `json:"command"`
	Description string   `json:"description"`
	Key         string   `json:"pattern_key"`
	Keys        []string `json:"pattern_keys"`
	SessionKey  string   `json:"session_key"`
	// Approval surface: "client" (SurfaceClient) when the person reaches the session through a client or a code editor, "gateway"
	// (SurfaceChats) for a chat app, "smart" for the auxiliary review, "transport:<name>" for an approval transport, "mcp-events/<server>"
	// for an MCP event subscription, or "mcp-elicitation" for an MCP server's question.
	Surface string `json:"surface"`
	// Transport request ID and digest for external approval transports.
	RequestID string `json:"request_id,omitempty"`
	Digest    string `json:"request_digest,omitempty"`
	// Whether this request coalesced onto an existing identical prompt.
	Coalesced bool   `json:"coalesced,omitempty"`
	Session   string `json:"session_id"`
	Turn      string `json:"turn_id"`
	Call      string `json:"tool_call_id"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

func (Approval) Point() string { return PreApprovalRequest }

// Approved is emitted when an approval request is resolved, denied, or timed out.
type Approved struct {
	Approval
	// Resolution choice: once, session, always, deny, timeout, cancelled, smart_approve, smart_deny, or transport_<failure>.
	Choice    string `json:"choice"`
	Cancelled string `json:"cancelled,omitempty"`
	// Automated decider when not resolved by a user ("aux_llm" or "transport:<name>").
	DecidedBy string `json:"decided_by,omitempty"`
	// Transport responder identifier, or empty for in-session user responses.
	By string `json:"answered_by,omitempty"`
}

func (Approved) Point() string { return PostApprovalResponse }

// HumanInput is emitted when the agent prompts the user for approval, clarification, or credentials.
type HumanInput struct {
	// Prompt kind: "approval", "clarify", "sudo", "secret", or "extension".
	Kind       string `json:"kind"`
	ID         string `json:"request_id"`
	Session    string `json:"session_id"`
	SessionKey string `json:"session_key"`
	Platform   string `json:"platform"`
	// Redacted prompt text shown to the user.
	Prompt string `json:"prompt"`
	Turn   string `json:"turn_id"`
	Call   string `json:"tool_call_id"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

func (HumanInput) Point() string { return HumanInputRequest }

// HumanAnswered is emitted after a human input prompt resolves.
type HumanAnswered struct {
	HumanInput
	Outcome string `json:"outcome"`
}

func (HumanAnswered) Point() string { return HumanInputResolved }

// RoomActivity is emitted for room member execution events during a turn.
type RoomActivity struct {
	Room       string `json:"room_id"`
	Thread     string `json:"thread_id"`
	Member     string `json:"member_id"`
	Turn       string `json:"turn_id"`
	Task       string `json:"task_id"`
	Generation int64  `json:"execution_generation"`
	// Event kind: tool.started, tool.progress, tool.completed, message.delta, message.interim, reasoning.delta, request.opened, turn.notice, or turn.error.
	Kind string `json:"kind"`
	// 1-based sequence number within this execution attempt.
	Seq int64 `json:"seq"`
	// Event text payload (stream delta, interim text, tool args/result, prompt, notice, or error).
	Text string `json:"text,omitempty"`
	// Tool name for tool-related events.
	Tool string `json:"tool,omitempty"`
	// Data use restrictions requested for this payload, such as zero_retention.
	DataUse []string `json:"data_use,omitempty"`
}

func (RoomActivity) Point() string { return RoomMemberActivity }

// Command surfaces reported in pre_command events.
const (
	// A client of the server.
	SurfaceClient = "client"
	// Messaging gateway.
	SurfaceChats = "gateway"
)

// Command is emitted before executing a slash command.
type Command struct {
	// Command origin: "client" or "gateway".
	Surface string `json:"surface"`
	Name    string `json:"command"`
	// Invoked command alias.
	Alias      string  `json:"alias_used"`
	Args       string  `json:"args_raw"`
	SessionKey *string `json:"session_key"`
	Platform   *string `json:"platform"`
}

func (Command) Point() string { return PreCommand }

func (c Command) call() string {
	if c.SessionKey == nil {
		return ""
	}
	return *c.SessionKey
}

// Compacted is emitted after session context compaction is persisted.
type Compacted struct {
	Session string `json:"session_id"`
	// Source session ID when history rotated to a new session, or empty.
	Old string `json:"old_session_id"`
	// Compaction kind: "summarize", "micro_summarize", "prune_tool_results", or "provider_native".
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	Before *int   `json:"before_tokens"`
	After  *int   `json:"after_tokens"`
	// Number of messages removed by compaction.
	Removed *int `json:"messages_removed"`
	// Cumulative summary count for the session, or nil for non-summary compactions.
	Count *int `json:"compression_count"`
}

func (Compacted) Point() string { return PostCompaction }

func (c Compacted) call() string { return c.Session }

// Benched is emitted when a provider account hits a limit or auth failure and is benched.
type Benched struct {
	Provider string    `json:"provider"`
	Account  Account   `json:"account"`
	Model    string    `json:"model,omitempty"`
	Resets   *int64    `json:"resets_at"`
	Reason   string    `json:"reason"`
	Ready    []Account `json:"ready"`
}

// Account identifies a provider credential entry.
type Account struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (Benched) Point() string { return AccountExhausted }

// JobIncident is emitted when a scheduled cron job incident opens, alerts, resolves, or closes.
type JobIncident struct {
	Profile string `json:"profile_name"`
	Job     string `json:"job_id"`
	Name    string `json:"job_name"`
	ID      string `json:"incident_id"`
	// Incident state: "detected", "alerted", "resolved", or "closed".
	State string `json:"state"`
	// Failure category: rate_limit, timeout, auth, delivery, config, script, agent, or unknown.
	Kind string `json:"failure_type"`
	// Redacted error text from the latest failure.
	Error    string  `json:"error"`
	Failures int     `json:"failures"`
	First    float64 `json:"first_seen_at"`
	Last     float64 `json:"last_seen_at"`
}

func (JobIncident) Point() string { return CronIncident }

// Transcription is emitted before audio transcription, allowing hooks to override model, language, or prompt.
type Transcription struct {
	File     string  `json:"file_path"`
	Provider string  `json:"provider"`
	Model    *string `json:"model"`
	Language *string `json:"language"`
	Prompt   *string `json:"prompt"`
	Source   *string `json:"source"`
}

func (Transcription) Point() string { return PreTranscription }

// Board identifies a kanban board, task, and profile.
type Board struct {
	Board   string `json:"board"`
	Task    string `json:"task_id"`
	Profile string `json:"profile_name"`
}

// BoardTaskClaimed is emitted when a worker claims a kanban task.
type BoardTaskClaimed struct {
	Board
	Assignee string `json:"assignee"`
	Run      int64  `json:"run_id"`
}

func (BoardTaskClaimed) Point() string { return KanbanTaskClaimed }

// BoardTaskCompleted is emitted when a kanban task is marked completed.
type BoardTaskCompleted struct {
	Board
	Assignee string `json:"assignee"`
	Run      int64  `json:"run_id"`
	Summary  string `json:"summary"`
	// Data use restrictions from worker inputs that may apply to the summary.
	DataUse []string `json:"data_use,omitempty"`
}

func (BoardTaskCompleted) Point() string { return KanbanTaskCompleted }

// BoardTaskBlocked is emitted when a kanban task is marked blocked.
type BoardTaskBlocked struct {
	Board
	Assignee string `json:"assignee"`
	Run      int64  `json:"run_id"`
	Reason   string `json:"reason"`
	// Data use restrictions from worker inputs that may apply to the reason.
	DataUse []string `json:"data_use,omitempty"`
}

func (BoardTaskBlocked) Point() string { return KanbanTaskBlocked }

// BoardTaskUpdated is emitted when a kanban task's profile, model, or fields are updated.
type BoardTaskUpdated struct {
	Board
	Assignee string   `json:"assignee"`
	Run      int64    `json:"run_id"`
	Changed  []string `json:"changed_fields"`
}

func (BoardTaskUpdated) Point() string { return KanbanTaskUpdated }

// BoardWorkerSpawned is emitted when a kanban worker starts on a task.
type BoardWorkerSpawned struct {
	Board
	Assignee  string `json:"assignee"`
	Run       int64  `json:"run_id"`
	Session   string `json:"session_id"`
	Workspace string `json:"workspace_path"`
}

func (BoardWorkerSpawned) Point() string { return KanbanWorkerSpawned }

// BoardWorkerStale is emitted when a kanban worker's lease goes stale and the task is requeued.
type BoardWorkerStale struct {
	Board
	Assignee string `json:"assignee"`
	Run      int64  `json:"run_id"`
	Session  string `json:"session_id"`
	Stale    bool   `json:"heartbeat_stale"`
	Retry    string `json:"retry_status"`
}

func (BoardWorkerStale) Point() string { return KanbanWorkerStaleClaim }

// BoardWorkerExited is emitted when a kanban worker exits without releasing its task.
type BoardWorkerExited struct {
	Board
	Assignee string `json:"assignee"`
	Run      int64  `json:"run_id"`
	Session  string `json:"session_id"`
	Kind     string `json:"exit_kind"`
	Outcome  string `json:"outcome"`
	Retry    string `json:"retry_status"`
}

func (BoardWorkerExited) Point() string { return KanbanWorkerExited }

// BoardDispatched is emitted after a kanban dispatcher pass completes.
type BoardDispatched struct {
	Board   string         `json:"board"`
	Profile string         `json:"profile_name"`
	DryRun  bool           `json:"dry_run"`
	Outcome string         `json:"outcome"`
	Result  map[string]any `json:"result"`
}

func (BoardDispatched) Point() string { return KanbanDispatchTick }

// Messages converts session messages into hook-compatible role/content maps.
func Messages(list []*sessionsv1.Message) []map[string]any {
	out := make([]map[string]any, 0, len(list))
	for _, m := range list {
		row := map[string]any{"role": strings.TrimPrefix(strings.ToLower(m.GetRole().String()), "role_"), "content": cmp.Or(m.GetSent(), m.GetText())}
		if m.GetReasoning() != "" {
			row["reasoning"] = m.GetReasoning()
		}
		if calls := m.GetToolCalls(); len(calls) > 0 {
			listed := make([]any, len(calls))
			for i, call := range calls {
				listed[i] = map[string]any{"id": call.GetId(), "type": "function",
					"function": map[string]any{"name": call.GetName(), "arguments": call.GetArguments()}}
			}
			row["tool_calls"] = listed
		}
		if m.GetToolCallId() != "" {
			row["tool_call_id"] = m.GetToolCallId()
		}
		if m.GetToolName() != "" {
			row["name"] = m.GetToolName()
		}
		out = append(out, row)
	}
	return out
}

// Optional returns &text, or nil when text is empty.
func Optional(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

// UsageOf converts provider usage to hook Usage, or nil when unavailable.
func UsageOf(u *provider.Usage) *Usage {
	if u == nil {
		return nil
	}
	return &Usage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Reasoning: u.Reasoning, Requests: 1,
		Prompt: u.Prompt(), Total: u.Prompt() + u.Output}
}

// Chars returns total rune length across message contents.
func Chars(list []*sessionsv1.Message) int {
	total := 0
	for _, m := range list {
		total += utf8.RuneCountInString(cmp.Or(m.GetSent(), m.GetText()))
	}
	return total
}

// System returns the first system message text, or empty if none.
func System(list []*sessionsv1.Message) string {
	for _, m := range list {
		if m.GetRole() == sessionsv1.Role_ROLE_SYSTEM {
			return m.GetText()
		}
	}
	return ""
}

// Parameters extracts non-sensitive model parameters and extra request fields for hook payloads.
func Parameters(request *provider.Request) map[string]any {
	out := map[string]any{}
	if request.MaxTokens > 0 {
		out["max_tokens"] = request.MaxTokens
	}
	if request.Temperature != nil {
		out["temperature"] = *request.Temperature
	}
	if request.Reasoning.Effort != "" {
		out["reasoning_effort"] = request.Reasoning.Effort
	}
	if request.Format != nil {
		out["response_format"] = request.Format
	}
	if len(request.Tools) > 0 {
		out["tool_count"] = len(request.Tools)
	}
	for key, value := range request.Extra {
		if !secret(key) {
			out[key] = value
		}
	}
	return out
}

// RequestView returns a sanitized, size-bounded request payload for hooks.
func RequestView(cfg *config.Config, request *provider.Request) any {
	body := map[string]any{"model": request.Model, "messages": Messages(request.Messages)}
	if len(request.Tools) > 0 {
		body["tools"] = request.Tools
	}
	if request.MaxTokens > 0 {
		body["max_tokens"] = request.MaxTokens
	}
	if request.Temperature != nil {
		body["temperature"] = *request.Temperature
	}
	if request.Reasoning.Effort != "" {
		body["reasoning_effort"] = request.Reasoning.Effort
	}
	if request.Format != nil {
		body["response_format"] = request.Format
	}
	for key, value := range request.Extra {
		body[key] = value
	}
	return Sanitize(cfg, map[string]any{"method": "POST", "body": body})
}

// ResponseView returns a sanitized, size-bounded response payload for hooks.
func ResponseView(cfg *config.Config, model string, response *provider.Response) any {
	message := response.Message
	calls := []any{}
	for _, call := range message.GetToolCalls() {
		calls = append(calls, map[string]any{"id": call.GetId(), "type": "function", "function": map[string]any{"name": call.GetName(),
			"arguments": call.GetArguments()}})
	}
	return Sanitize(cfg, map[string]any{"model": model, "upstream_provider": nil, "finish_reason": Optional(response.FinishReason),
		"assistant_message": map[string]any{"role": "assistant", "content": message.GetText(), "tool_calls": calls}, "usage": UsageOf(response.Usage)})
}

// Topics of change signals. A feature raises its topic when the list a client fetches from it moved.
const (
	ChangedCron              = "cron"
	ChangedProjects          = "projects"
	ChangedSkills            = "skills"
	ChangedPlatforms         = "platforms"
	ChangedPairing           = "pairing"
	ChangedPet               = "pet"
	ChangedHatches           = "hatches"
	ChangedWebhooks          = "webhooks"
	ChangedWebhookDeliveries = "webhook_deliveries"
	ChangedLanguages         = "languages"
)

// Change says that something a client lists moved, so the client fetches it again instead of polling for it.
type Change struct {
	// Topic names what moved, such as ChangedCron.
	Topic string
	// Profile the change belongs to, or "" when it is not tied to one profile.
	Profile string
	// IDs of the items that moved when the feature knows them. Empty means the whole list.
	IDs []string
}

// Changes carries change signals from the features that own a list to the listeners that tell clients. Raise never blocks on a
// listener: each listener decides how to queue what it hears.
type Changes struct {
	mu        sync.Mutex
	next      int
	listeners map[int]func(Change)
}

// NewChanges returns an empty signal carrier.
func NewChanges() *Changes {
	return &Changes{listeners: map[int]func(Change){}}
}

// Raise tells every listener that change happened. A nil carrier and a change without a topic raise nothing.
func (c *Changes) Raise(change Change) {
	if c == nil || change.Topic == "" {
		return
	}
	c.mu.Lock()
	heard := make([]func(Change), 0, len(c.listeners))
	for _, listener := range c.listeners {
		heard = append(heard, listener)
	}
	c.mu.Unlock()
	for _, listener := range heard {
		listener(change)
	}
}

// Listen calls fn for every change raised until the returned function runs. fn must return quickly and must not call Raise.
func (c *Changes) Listen(fn func(Change)) (stop func()) {
	if c == nil || fn == nil {
		return func() {}
	}
	c.mu.Lock()
	id := c.next
	c.next++
	c.listeners[id] = fn
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.listeners, id)
		c.mu.Unlock()
	}
}
