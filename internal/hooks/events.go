package hooks

import (
	"cmp"
	"context"
	"math/big"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Turn a firing happens in: the session and the task it runs as, the turn and the model request it is at, the surface it is shown on and the
// folder it works in. The agent puts it on the context of each turn, so whatever fires inside the turn names it
type Turn struct {
	Session  string
	Task     string
	ID       string
	Request  string
	Platform string
	Cwd      string
	// Task of the helper model the model request is for, such as title_generation. Empty for a request of the agent's own
	Helper string
	// Data use limits of the content the turn handed its model so far, such as zero_retention
	DataUse []string
}

type turnKey struct{}

type callKey struct{}

// Context carrying the turn
func WithTurn(ctx context.Context, turn Turn) context.Context {
	return context.WithValue(ctx, turnKey{}, turn)
}

// Turn the context carries, empty outside one
func TurnOf(ctx context.Context) Turn {
	turn, _ := ctx.Value(turnKey{}).(Turn)
	return turn
}

// Context carrying the tool call that runs, so what fires inside it names the call
func WithCall(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, callKey{}, id)
}

// Tool call the context carries, empty outside one
func CallOf(ctx context.Context) string {
	id, _ := ctx.Value(callKey{}).(string)
	return id
}

type boardTaskKey struct{}

// Context carrying the board task a worker works on, which every firing inside its turns names
func WithBoardTask(ctx context.Context, task string) context.Context {
	return context.WithValue(ctx, boardTaskKey{}, task)
}

// Board task the context carries, empty outside a worker's turns
func BoardTaskOf(ctx context.Context) string {
	task, _ := ctx.Value(boardTaskKey{}).(string)
	return task
}

// Tool call a point fires for
type Call struct {
	Tool    string         `json:"tool_name"`
	Args    map[string]any `json:"args"`
	Task    string         `json:"task_id"`
	Session string         `json:"session_id"`
	ID      string         `json:"tool_call_id"`
	Turn    string         `json:"turn_id"`
	Request string         `json:"api_request_id"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (c Call) call() string { return cmp.Or(c.ID, c.Turn) }

// A tool call about to run, which a hook may block, rewrite or hold for the user's approval
type ToolCall struct {
	Call
	Trace []any `json:"middleware_trace"`
}

func (ToolCall) Point() string { return PreToolCall }

// What came of a tool call
type Outcome struct {
	Call
	Result string `json:"result"`
	// Milliseconds it took
	Duration int64 `json:"duration_ms"`
	// ok, error or blocked
	Status string `json:"status"`
	// tool_error or plugin_block, and what went wrong. nil for a call that went well
	ErrorType    *string `json:"error_type"`
	ErrorMessage *string `json:"error_message"`
}

// A tool call that finished
type ToolDone struct {
	Outcome
	Trace []any `json:"middleware_trace"`
}

func (ToolDone) Point() string { return PostToolCall }

// The result of a finished tool call, which a hook may replace before the model reads it
type ToolResult struct {
	Outcome
}

func (ToolResult) Point() string { return TransformToolResult }

// Output of a terminal command, which a hook may replace before it is cut to fit and the model reads it
type TerminalOutput struct {
	Command string `json:"command"`
	Output  string `json:"output"`
	// Exit code, nil while a background process still runs
	ReturnCode *int   `json:"returncode"`
	Task       string `json:"task_id"`
	// Backend the command ran on, empty for a background process
	Backend string `json:"env_type"`
	ID      string `json:"tool_call_id"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (TerminalOutput) Point() string { return TransformTerminalOutput }

func (t TerminalOutput) call() string { return t.ID }

// A user message about to start a turn, which a hook may refuse or give context to
type Prompt struct {
	Session string `json:"session_id"`
	Task    string `json:"task_id"`
	Turn    string `json:"turn_id"`
	// What the user sent
	Message string `json:"user_message"`
	// The session's messages, the message last
	History []map[string]any `json:"conversation_history"`
	First   bool             `json:"is_first_turn"`
	Model   string           `json:"model"`
	// Surface the session is shown on
	Platform string `json:"platform"`
	// Session of the agent that delegated, nil for a session of its own
	Parent *string `json:"parent_session_id"`
	// Who sent it on a messaging platform, nil elsewhere
	Sender *string `json:"sender_id"`
	// What the sender is called there, and whether the sender is another bot
	SenderName string `json:"sender_name,omitempty"`
	SenderBot  bool   `json:"sender_is_bot,omitempty"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
	// Work the hooks hold until every hook passed the message, nil outside PreLLMCall
	cleared *clearance
}

func (Prompt) Point() string { return PreLLMCall }

func (p Prompt) call() string { return p.Turn }

// Cleared holds the work until every pre_llm_call hook passed the message and drops it when one blocked it, so nothing the work sends out,
// such as a turn begun and a recall asked of an outside memory service, carries a message a hook held back. The context and the notice
// the work gives lead those the hooks gave at once, taken as the work gives them. Work held once the hooks ran, such as by a hook still
// running past its time limit, is dropped, and so is the work of a prompt fired outside a turn's start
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

// The work the pre_llm_call hooks of one turn's start held until the message was cleared, in the order they held it
type clearance struct {
	mu     sync.Mutex
	closed bool
	work   []func(ctx context.Context) *Result
}

// close ends the holding once the hooks ran and returns the work held
func (c *clearance) close() []func(ctx context.Context) *Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return c.work
}

// The reply a turn ends with, which a hook may rewrite
type Reply struct {
	Text     string `json:"response_text"`
	Session  string `json:"session_id"`
	Model    string `json:"model"`
	Platform string `json:"platform"`
	Turn     string `json:"turn_id"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (Reply) Point() string { return TransformLLMOutput }

func (r Reply) call() string { return r.Turn }

// A turn that answered
type Answered struct {
	Session  string           `json:"session_id"`
	Task     string           `json:"task_id"`
	Turn     string           `json:"turn_id"`
	Message  string           `json:"user_message"`
	Response string           `json:"assistant_response"`
	History  []map[string]any `json:"conversation_history"`
	Model    string           `json:"model"`
	// Provider the model that answered last is of
	Provider string `json:"provider"`
	Platform string `json:"platform"`
	// Lease a consented user plugin redeems to ask a side question of the turn, nil while no such plugin is loaded
	Token *string `json:"side_question_token"`
	// Cadence of the reviews of memory and skills the turn ended on, nil while nothing keeps it
	Review *ReviewSignals `json:"review_signals"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (Answered) Point() string { return PostLLMCall }

func (a Answered) call() string { return a.Turn }

// Each callback gets the review signals as a copy of its own, so none changes what the next one reads
func (a Answered) apart() Event {
	if a.Review != nil {
		review := *a.Review
		a.Review = &review
	}
	return a
}

// Event whose callbacks each get a copy of their own of what it points to
type parted interface {
	apart() Event
}

// The cadence of the self-learning reviews a turn ended on: tool-calling model steps since the last skill review and user turns since the
// last memory review, whether each review is due by the very decision the agent makes on it, whether a due review would run in the
// background for the session, and the two intervals the settings give
type ReviewSignals struct {
	SkillIterations int  `json:"tool_iterations_since_skill_review"`
	MemoryTurns     int  `json:"user_turns_since_memory_review"`
	SkillDue        bool `json:"skill_review_due"`
	MemoryDue       bool `json:"memory_review_due"`
	Background      bool `json:"background_review_enabled"`
	SkillEvery      int  `json:"skill_nudge_interval"`
	MemoryEvery     int  `json:"memory_nudge_interval"`
}

// Something a chat app tells of beside the messages people write, such as a reaction set on a message, from someone the profile lets
// in there: the app, what kind of thing happened, and what the app told of it
type PlatformEvent struct {
	Platform string         `json:"platform"`
	Kind     string         `json:"event_type"`
	Payload  map[string]any `json:"payload"`
}

func (PlatformEvent) Point() string { return GatewayPlatformEvent }

// The chat apps of a profile starting, as the service that keeps their connections starts: the apps the profile turned on and set up,
// by name, each connecting
type GatewayStarted struct {
	Platforms []string `json:"platforms"`
	Profile   string   `json:"profile_name"`
}

func (GatewayStarted) Point() string { return GatewayStartup }

// Where a reply streams, which every stream event names
type Stream struct {
	Turn string `json:"turn_id"`
	// Model calls of the turn so far
	Iteration int    `json:"iteration"`
	Session   string `json:"session_id"`
	Model     string `json:"model"`
	Provider  string `json:"provider"`
	Surface   string `json:"surface"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

// A reply that began to stream
type Started struct {
	Stream
}

func (Started) Point() string { return StreamStart }

// A piece of a streaming reply: its text, or its reasoning when hooks.stream_reasoning lets hooks see it
type Delta struct {
	Stream
	Text string `json:"delta"`
	// text or reasoning
	Kind string `json:"kind"`
}

func (Delta) Point() string { return StreamDelta }

// A reply that ended streaming
type Ended struct {
	Stream
	Text     string `json:"final_text"`
	Finished bool   `json:"finished"`
	// Why it ended early, nil when it did not
	Error *string `json:"error"`
}

func (Ended) Point() string { return StreamEnd }

// Text the agent said while it went on working, such as before its tool calls
type Interim struct {
	Stream
	Text string `json:"text"`
	// The user saw it stream already
	Streamed bool `json:"already_streamed"`
}

func (Interim) Point() string { return InterimMessage }

// A turn that changed code about to end, which a hook may send back to check its work
type Verify struct {
	Session  string `json:"session_id"`
	Platform string `json:"platform"`
	Model    string `json:"model"`
	// The session works on code
	Coding bool `json:"coding"`
	// Times hooks sent this turn back so far
	Attempt int    `json:"attempt"`
	Final   string `json:"final_response"`
	// Files the turn's writes landed in
	Changed []string `json:"changed_paths"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (Verify) Point() string { return PreVerify }

// The model request a point fires for
type Request struct {
	Task     string `json:"task_id"`
	Turn     string `json:"turn_id"`
	ID       string `json:"api_request_id"`
	Session  string `json:"session_id"`
	Platform string `json:"platform"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	// Address of the provider as the settings it was read from write it, every ${NAME} kept
	BaseURL string `json:"base_url"`
	Mode    string `json:"api_mode"`
	// Model calls of the turn, this one counted
	Count int `json:"api_call_count"`
	// When it was sent, in seconds since the epoch
	Started float64 `json:"started_at"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (r Request) call() string { return r.Turn }

// A model request about to be sent
type APIRequest struct {
	Request
	Message  string           `json:"user_message"`
	History  []map[string]any `json:"conversation_history"`
	Retries  int              `json:"retry_count"`
	Messages []map[string]any `json:"request_messages"`
	System   string           `json:"system_prompt"`
	// Messages, tools, rough tokens and characters of the request
	MessageCount int `json:"message_count"`
	ToolCount    int `json:"tool_count"`
	Tokens       int `json:"approx_input_tokens"`
	Chars        int `json:"request_char_count"`
	// Most tokens the reply may take, nil for the provider's limit
	MaxTokens *int  `json:"max_tokens"`
	Trace     []any `json:"middleware_trace"`
	// Body is the sent request, with secrets masked and cut only past the hooks.payload_max_chars limit the user set.
	Body any `json:"request"`
	// What the request asks the model with as it sets them, such as temperature, max_tokens, reasoning_effort and response_format, and the
	// fields it puts at the top of the body
	Parameters map[string]any `json:"model_parameters"`
	// The messages as they are sent, the images and videos they carry among them, for the callbacks of this process alone
	Sent []*sessionsv1.Message `json:"-"`
}

func (APIRequest) Point() string { return PreAPIRequest }

// What a model call cost by the prices of its model
type Cost struct {
	// USD of the whole call, nil when its price is not known
	Total *float64 `json:"total_usd"`
	// USD of each part the price prices: input, output, cache_read, cache_write and request
	Parts map[string]float64 `json:"parts,omitempty"`
	// estimated, included or unknown, and where the price came from
	Status string `json:"status"`
	Source string `json:"source"`
}

// Cost of a call as the hooks read it: the whole and each part in USD, nil for an amount not known, with its standing and where its
// price came from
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

// Tokens a model call took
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

// A model request that was answered
type APIResponse struct {
	Request
	// Seconds it took, and when it ended and its first piece came, in seconds since the epoch
	Duration  float64  `json:"api_duration"`
	Finished  float64  `json:"ended_at"`
	FirstAt   *float64 `json:"first_chunk_at"`
	Finish    *string  `json:"finish_reason"`
	Messages  int      `json:"message_count"`
	Answering string   `json:"response_model"`
	// Body is the received reply, with secrets masked and cut only past the hooks.payload_max_chars limit the user set.
	Body  any    `json:"response"`
	Usage *Usage `json:"usage"`
	// Tokens the model takes in at once, nil when not known
	Window    *int           `json:"context_length"`
	Assistant map[string]any `json:"assistant_message"`
	Chars     int            `json:"assistant_content_chars"`
	ToolCalls int            `json:"assistant_tool_call_count"`
	// What the reference models of a mixture of agents answered, nil for a request of one model
	References any `json:"moa_references"`
	// What the call cost by the prices of the model that answered it, nil when the provider said nothing of the tokens it took
	Cost *Cost `json:"cost"`
}

func (APIResponse) Point() string { return PostAPIRequest }

// What went wrong with a request
type Failure struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// A model request that failed
type APIError struct {
	Request
	Duration float64 `json:"api_duration"`
	Finished float64 `json:"ended_at"`
	Status   *int    `json:"status_code"`
	Retries  int     `json:"retry_count"`
	// Retries the request may take, whether this failure is one to retry, and why it failed as the agent reads it
	MaxRetries int     `json:"max_retries"`
	Retryable  bool    `json:"retryable"`
	Reason     *string `json:"reason"`
	Error      Failure `json:"error"`
	Body       any     `json:"request"`
}

func (APIError) Point() string { return APIRequestError }

// A request of a helper model's task, one per attempt of a route
type Auxiliary struct {
	Session  string `json:"session_id"`
	Task     string `json:"task_id"`
	Turn     string `json:"turn_id"`
	Platform string `json:"platform"`
	// Task of the helper model, such as title_generation
	Job      string `json:"aux_task"`
	ID       string `json:"api_request_id"`
	Retries  int    `json:"retry_count"`
	Count    int    `json:"api_call_count"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	// Address of the provider as the settings it was read from write it, every ${NAME} kept
	BaseURL  string  `json:"base_url"`
	Mode     string  `json:"api_mode"`
	Streamed bool    `json:"streaming"`
	Started  float64 `json:"started_at"`
	Messages int     `json:"message_count"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (a Auxiliary) call() string { return a.Turn }

// A helper model's request about to be sent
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

// A helper model's request that was answered or failed
type AuxResponse struct {
	Auxiliary
	Finished float64 `json:"ended_at"`
	Duration float64 `json:"api_duration"`
	// What failed, kind and message, and its kind. nil for an answer
	Error     *string `json:"error"`
	ErrorType *string `json:"error_type"`
	Finish    *string `json:"finish_reason"`
	Answering *string `json:"response_model"`
	Usage     *Usage  `json:"usage"`
	Body      any     `json:"response"`
	Chars     int     `json:"assistant_content_chars"`
	ToolCalls int     `json:"assistant_tool_call_count"`
	// What the call cost by the prices of the model that answered it, nil for a failure or a reply that told no tokens
	Cost *Cost `json:"cost"`
}

func (AuxResponse) Point() string { return PostAuxiliaryCall }

// A failed model request, which a plugin may classify in place of the agent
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
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (Classify) Point() string { return TransformAPIErrorClassification }

// How a plugin classified a failed request
type Classification struct {
	// Why it failed, one of the reasons the agent knows
	Reason string
	// What the agent does about it, each nil to leave it to the agent
	Retryable, Compress, Rotate, Fallback *bool
	// Message is the text shown to the user.
	Message string
	Context map[string]any
}

// A session that starts, its prompt built for the first time
type SessionStarted struct {
	Session  string `json:"session_id"`
	Model    string `json:"model"`
	Platform string `json:"platform"`
}

func (SessionStarted) Point() string { return SessionStart }

// A turn of a session that ended, however it ended
type TurnEnded struct {
	Session     string `json:"session_id"`
	Task        string `json:"task_id"`
	Turn        string `json:"turn_id"`
	Completed   bool   `json:"completed"`
	Failed      bool   `json:"failed"`
	Interrupted bool   `json:"interrupted"`
	// How it ended, such as text_response(stop)
	Reason   string `json:"turn_exit_reason"`
	Model    string `json:"model"`
	Platform string `json:"platform"`
}

func (TurnEnded) Point() string { return SessionEnd }

func (t TurnEnded) call() string { return t.Turn }

// A session closed for good, whose hooks may have something to tell the user
type Finalized struct {
	Session  string `json:"session_id"`
	Platform string `json:"platform"`
	// Why it closed: shutdown, new_session, or as the session store ends it
	Reason string `json:"reason"`
	// For a session a window left for a new one, the two of them
	Old *string `json:"old_session_id,omitempty"`
	New *string `json:"new_session_id,omitempty"`
}

func (Finalized) Point() string { return SessionFinalize }

// A window that left its session for a new one
type Reset struct {
	Session  *string `json:"session_id"`
	Reason   string  `json:"reason"`
	Platform string  `json:"platform"`
	Old      *string `json:"old_session_id"`
	New      *string `json:"new_session_id"`
}

func (Reset) Point() string { return SessionReset }

// A session that moved to work in another folder: by a user's /cd, into a project or a worktree, or at an extension's request
type SessionMoved struct {
	Session string `json:"session_id"`
	From    string `json:"from"`
	To      string `json:"cwd"`
	// Git branch and repository root of the folder it works in now, and the project the folder lies in, by its id and name. Empty for none
	Branch  string `json:"git_branch,omitempty"`
	Root    string `json:"git_root,omitempty"`
	Project string `json:"project_id,omitempty"`
	Title   string `json:"project,omitempty"`
}

func (SessionMoved) Point() string { return SessionMove }

// Sessions taken out of the store
type Deleted struct {
	Session string `json:"session_id"`
	// delete, prune, archive or empty_sweep
	Reason  string  `json:"reason"`
	Profile *string `json:"profile"`
	// Every session it took out, when more than one
	IDs []string `json:"deleted_ids,omitempty"`
}

func (Deleted) Point() string { return SessionDelete }

// A change of a skill's state its usage records
type Skill struct {
	// loaded, viewed, patched, created, installed, archived and the like
	Action string `json:"action"`
	Name   string `json:"skill_name"`
	// Where it comes from: bundled, installed, agent_created, external, local or unknown
	Provenance string `json:"provenance"`
	Task       string `json:"task_id"`
	Session    string `json:"session_id"`
	Uses       any    `json:"use_count"`
	Reused     any    `json:"reused"`
	Patched    any    `json:"reuse_after_patch"`
}

func (Skill) Point() string { return SkillLifecycle }

// A subagent the agent delegated a task to, about to start
type SubagentStarted struct {
	Parent       *string `json:"parent_session_id"`
	ParentTurn   string  `json:"parent_turn_id"`
	ParentAgent  *string `json:"parent_subagent_id"`
	ChildSession *string `json:"child_session_id"`
	ChildAgent   string  `json:"child_subagent_id"`
	Role         string  `json:"child_role"`
	Goal         string  `json:"child_goal"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (SubagentStarted) Point() string { return SubagentStart }

// A tool call of a subagent, as its stop tells it
type Step struct {
	Tool string `json:"tool_name"`
	// Names of its arguments and the paths and addresses it acted on
	Input  map[string]any `json:"tool_input"`
	In     int            `json:"input_bytes"`
	Out    *int           `json:"output_bytes"`
	Status string         `json:"status"`
}

// A subagent at work: one of its tool calls starting
type SubagentProgressed struct {
	Parent       *string `json:"parent_session_id"`
	ChildSession *string `json:"child_session_id"`
	ChildAgent   string  `json:"child_subagent_id"`
	// Title of the tool, and what the call works on as the window names it beside the title
	Tool    string `json:"tool_name"`
	Subject string `json:"subject"`
	// Tool calls it started so far
	Calls int `json:"tool_calls"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (SubagentProgressed) Point() string { return SubagentProgress }

// A subagent that finished its task: completed, or failed, timed out or stopped (interrupted), as its status says
type SubagentStopped struct {
	Parent       *string `json:"parent_session_id"`
	ParentTurn   string  `json:"parent_turn_id"`
	ChildSession *string `json:"child_session_id"`
	ChildAgent   string  `json:"child_subagent_id"`
	Role         *string `json:"child_role"`
	// Task the subagent was handed, as its start told it
	Goal     string  `json:"child_goal"`
	Summary  *string `json:"child_summary"`
	Status   string  `json:"child_status"`
	Steps    []Step  `json:"tool_call_history"`
	Duration int64   `json:"duration_ms"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (SubagentStopped) Point() string { return SubagentStop }

// An approval about to be asked
type Approval struct {
	Command     string   `json:"command"`
	Description string   `json:"description"`
	Key         string   `json:"pattern_key"`
	Keys        []string `json:"pattern_keys"`
	SessionKey  string   `json:"session_key"`
	// Where it is asked: the session, smart for the helper model's review, transport:<name> for an approval transport
	Surface string `json:"surface"`
	// Request a transport is handed and its digest, for an approval through one
	RequestID string `json:"request_id,omitempty"`
	Digest    string `json:"request_digest,omitempty"`
	// It waits on an identical prompt already asked
	Coalesced bool   `json:"coalesced,omitempty"`
	Session   string `json:"session_id"`
	Turn      string `json:"turn_id"`
	Call      string `json:"tool_call_id"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (Approval) Point() string { return PreApprovalRequest }

// An approval that was answered, refused or not answered in time
type Approved struct {
	Approval
	// once, session, always, deny, timeout, cancelled, smart_approve, smart_deny or transport_<failure>
	Choice    string `json:"choice"`
	Cancelled string `json:"cancelled,omitempty"`
	// Who decided it when the user did not, aux_llm for the smart reviewer and transport:<name> for a transport in place of the session
	DecidedBy string `json:"decided_by,omitempty"`
	// Who answered through a transport, the transport and the user it says answered. Empty for the user in the session or the app
	By string `json:"answered_by,omitempty"`
}

func (Approved) Point() string { return PostApprovalResponse }

// The user asked for something, an approval, an answer or a password
type HumanInput struct {
	// approval, clarify, sudo, or extension for questions an extension asks
	Kind       string `json:"kind"`
	ID         string `json:"request_id"`
	Session    string `json:"session_id"`
	SessionKey string `json:"session_key"`
	Platform   string `json:"platform"`
	// What the user is asked, secrets masked
	Prompt string `json:"prompt"`
	Turn   string `json:"turn_id"`
	Call   string `json:"tool_call_id"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (HumanInput) Point() string { return HumanInputRequest }

// What became of asking the user
type HumanAnswered struct {
	HumanInput
	Outcome string `json:"outcome"`
}

func (HumanAnswered) Point() string { return HumanInputResolved }

// Something a member of a room does while it answers
type RoomActivity struct {
	Room       string `json:"room_id"`
	Thread     string `json:"thread_id"`
	Member     string `json:"member_id"`
	Turn       string `json:"turn_id"`
	Task       string `json:"task_id"`
	Generation int64  `json:"execution_generation"`
	// tool.started, tool.progress, tool.completed, message.delta, message.interim, reasoning.delta, request.opened, turn.notice or
	// turn.error
	Kind string `json:"kind"`
	// Count of the events of this try so far, from 1
	Seq int64 `json:"seq"`
	// What was said, asked or told: the text of a delta or of what the member said between its steps, what a tool was called with or
	// gave back, what an approval would run or a question asks, the notice, or why the reply failed
	Text string `json:"text,omitempty"`
	// Tool the event is of, by its name, for the events of tools
	Tool string `json:"tool,omitempty"`
	// Data use limits the content asks of whoever receives it, such as zero_retention. Empty for content that asks none
	DataUse []string `json:"data_use,omitempty"`
}

func (RoomActivity) Point() string { return RoomMemberActivity }

// Where a slash command was typed, as pre_command names it
const (
	// The app and the command line
	SurfaceApp = "cli"
	// A chat of a chat app
	SurfaceChats = "gateway"
)

// A slash command about to run
type Command struct {
	// Where it was typed: cli for the app and the command line, gateway for a chat of a chat app
	Surface string `json:"surface"`
	Name    string `json:"command"`
	// Name it was typed as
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

// A compaction of a session's context that was stored
type Compacted struct {
	Session string `json:"session_id"`
	// Session it came from when the conversation went on in a new one, empty when it did not
	Old string `json:"old_session_id"`
	// summarize, micro_summarize, prune_tool_results or provider_native
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	Before *int   `json:"before_tokens"`
	After  *int   `json:"after_tokens"`
	// Messages it folded away
	Removed *int `json:"messages_removed"`
	// Summaries the session's context took so far, this one counted. nil for a compaction that is no summary
	Count *int `json:"compression_count"`
}

func (Compacted) Point() string { return PostCompaction }

func (c Compacted) call() string { return c.Session }

// An account of a provider benched as it reached a limit or its sign-in was refused: the provider, the account, when the limit lifts as
// the provider said (seconds since the epoch, nil when it said nothing), why, and the other accounts of the provider ready to take its place
type Benched struct {
	Provider string    `json:"provider"`
	Account  Account   `json:"account"`
	Resets   *int64    `json:"resets_at"`
	Reason   string    `json:"reason"`
	Ready    []Account `json:"ready"`
}

// An account of a provider, by the name it is kept under and its title
type Account struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (Benched) Point() string { return AccountExhausted }

// An incident of a scheduled job that keeps failing as it opens, is told, closes as a run went well, or a user acknowledges it
type JobIncident struct {
	Profile string `json:"profile_name"`
	Job     string `json:"job_id"`
	Name    string `json:"job_name"`
	ID      string `json:"incident_id"`
	// detected, alerted, resolved or closed
	State string `json:"state"`
	// Kind of failure: rate_limit, timeout, auth, delivery, config, script, agent or unknown
	Kind string `json:"failure_type"`
	// Error of its last failure, its secrets masked
	Error    string  `json:"error"`
	Failures int     `json:"failures"`
	First    float64 `json:"first_seen_at"`
	Last     float64 `json:"last_seen_at"`
}

func (JobIncident) Point() string { return CronIncident }

// Audio about to be transcribed, whose model, language and prompt a hook may set
type Transcription struct {
	File     string  `json:"file_path"`
	Provider string  `json:"provider"`
	Model    *string `json:"model"`
	Language *string `json:"language"`
	Prompt   *string `json:"prompt"`
	Source   *string `json:"source"`
}

func (Transcription) Point() string { return PreTranscription }

// Board and task a firing of the shared task board is about, and the profile whose hooks run it
type Board struct {
	Board   string `json:"board"`
	Task    string `json:"task_id"`
	Profile string `json:"profile_name"`
}

// A task of the board taken by a worker
type BoardTaskClaimed struct {
	Board
	Assignee string `json:"assignee"`
	Run      int64  `json:"run_id"`
}

func (BoardTaskClaimed) Point() string { return KanbanTaskClaimed }

// A task of the board marked done
type BoardTaskCompleted struct {
	Board
	Assignee string `json:"assignee"`
	Run      int64  `json:"run_id"`
	Summary  string `json:"summary"`
	// Data use limits of what the worker read, which its summary may carry
	DataUse []string `json:"data_use,omitempty"`
}

func (BoardTaskCompleted) Point() string { return KanbanTaskCompleted }

// A task of the board blocked
type BoardTaskBlocked struct {
	Board
	Assignee string `json:"assignee"`
	Run      int64  `json:"run_id"`
	Reason   string `json:"reason"`
	// Data use limits of what the worker read, which its reason may carry
	DataUse []string `json:"data_use,omitempty"`
}

func (BoardTaskBlocked) Point() string { return KanbanTaskBlocked }

// A task of the board changed: given to another profile, held to another model, or edited
type BoardTaskUpdated struct {
	Board
	Assignee string   `json:"assignee"`
	Run      int64    `json:"run_id"`
	Changed  []string `json:"changed_fields"`
}

func (BoardTaskUpdated) Point() string { return KanbanTaskUpdated }

// A worker of the board started on a task, in its session and workspace
type BoardWorkerSpawned struct {
	Board
	Assignee  string `json:"assignee"`
	Run       int64  `json:"run_id"`
	Session   string `json:"session_id"`
	Workspace string `json:"workspace_path"`
}

func (BoardWorkerSpawned) Point() string { return KanbanWorkerSpawned }

// A task of the board whose worker went away or stopped making progress, put back to be started again
type BoardWorkerStale struct {
	Board
	Assignee string `json:"assignee"`
	Run      int64  `json:"run_id"`
	Session  string `json:"session_id"`
	Stale    bool   `json:"heartbeat_stale"`
	Retry    string `json:"retry_status"`
}

func (BoardWorkerStale) Point() string { return KanbanWorkerStaleClaim }

// A worker of the board that ended without handing its task back, and what became of the task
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

// A pass of the board's dispatcher, and what it did
type BoardDispatched struct {
	Board   string         `json:"board"`
	Profile string         `json:"profile_name"`
	DryRun  bool           `json:"dry_run"`
	Outcome string         `json:"outcome"`
	Result  map[string]any `json:"result"`
}

func (BoardDispatched) Point() string { return KanbanDispatchTick }

// Messages of a session as hooks read them: role, content, the tool calls an answer made and the call a result is of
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

// Text as a nullable value, nil for empty
func Optional(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

// Tokens a model call took as hooks read them, nil when the provider said nothing of them
func UsageOf(u *provider.Usage) *Usage {
	if u == nil {
		return nil
	}
	return &Usage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Reasoning: u.Reasoning, Requests: 1,
		Prompt: u.Prompt(), Total: u.Prompt() + u.Output}
}

// Characters of the text of the messages, which a rough count of their tokens divides by four
func Chars(list []*sessionsv1.Message) int {
	total := 0
	for _, m := range list {
		total += utf8.RuneCountInString(cmp.Or(m.GetSent(), m.GetText()))
	}
	return total
}

// Text of the first system message, empty when there is none
func System(list []*sessionsv1.Message) string {
	for _, m := range list {
		if m.GetRole() == sessionsv1.Role_ROLE_SYSTEM {
			return m.GetText()
		}
	}
	return ""
}

// Parameters returns the request's model parameters for hooks: the token limit, the temperature, the reasoning effort, the reply format,
// the offered tools, and the fields at the top of its body, except those that contain a credential.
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

// RequestView returns the request for hooks: the sent body, with secrets masked and cut only past the hooks.payload_max_chars limit the
// user set.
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

// ResponseView returns the reply for hooks: the model, the finish reason, the assistant's message and the tokens, with secrets masked and
// cut only past the hooks.payload_max_chars limit the user set.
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
