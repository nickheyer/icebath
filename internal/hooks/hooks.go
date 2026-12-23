// Package hooks defines the agent's lifecycle hook points and executes registered plugin and shell callbacks.
package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	hooksconfig "github.com/lotekrelay/icebath/v2/internal/hooks/config"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Registered hook point names.
const (
	PreToolCall                     = "pre_tool_call"
	PostToolCall                    = "post_tool_call"
	TransformTerminalOutput         = "transform_terminal_output"
	TransformToolResult             = "transform_tool_result"
	TransformLLMOutput              = "transform_llm_output"
	PreLLMCall                      = "pre_llm_call"
	PostLLMCall                     = "post_llm_call"
	StreamStart                     = "on_stream_start"
	StreamDelta                     = "on_stream_delta"
	StreamEnd                       = "on_stream_end"
	InterimMessage                  = "on_interim_message"
	PreVerify                       = "pre_verify"
	PreAPIRequest                   = "pre_api_request"
	PostAPIRequest                  = "post_api_request"
	APIRequestError                 = "api_request_error"
	PreAuxiliaryCall                = "pre_auxiliary_call"
	PostAuxiliaryCall               = "post_auxiliary_call"
	TransformAPIErrorClassification = "transform_api_error_classification"
	SessionStart                    = "on_session_start"
	SessionOpen                     = "on_session_open"
	SessionEnd                      = "on_session_end"
	SessionFinalize                 = "on_session_finalize"
	SessionReset                    = "on_session_reset"
	SessionMove                     = "on_session_move"
	SessionDelete                   = "on_session_delete"
	SkillLifecycle                  = "on_skill_lifecycle"
	SubagentStart                   = "subagent_start"
	SubagentProgress                = "subagent_progress"
	SubagentStop                    = "subagent_stop"
	PreGatewayDispatch              = "pre_gateway_dispatch"
	PostGatewayAdmission            = "post_gateway_admission"
	AgentLoopStopped                = "agent_loop_stopped"
	PreApprovalRequest              = "pre_approval_request"
	PostApprovalResponse            = "post_approval_response"
	HumanInputRequest               = "on_human_input_request"
	HumanInputResolved              = "on_human_input_resolved"
	RoomMemberActivity              = "on_room_member_activity"
	PreTranscription                = "pre_transcription"
	KanbanTaskClaimed               = "kanban_task_claimed"
	KanbanTaskCompleted             = "kanban_task_completed"
	KanbanTaskBlocked               = "kanban_task_blocked"
	KanbanWorkerSpawned             = "on_kanban_worker_spawned"
	KanbanWorkerExited              = "on_kanban_worker_exited"
	KanbanWorkerStaleClaim          = "on_kanban_worker_stale_claim"
	KanbanTaskUpdated               = "on_kanban_task_updated"
	KanbanDispatchTick              = "on_kanban_dispatch_tick"
	GatewayPlatformEvent            = "gateway_platform_event"
	GatewayStartup                  = "on_gateway_startup"
	PreCommand                      = "pre_command"
	PostCompaction                  = "post_compaction"
	CompactionMarked                = "compaction_mark"
	AccountExhausted                = "on_account_exhausted"
	CronIncident                    = "on_cron_incident"
)

// Point defines execution policy for callbacks registered on a hook point.
type Point struct {
	Name string
	// Whether callbacks time out after hooks.callback_timeout and continue in the background.
	Bounded bool
	// Whether callback failures or timeouts block the guarded action.
	FailClosed bool
	// Whether the point fires per tool call and supports tool filtering.
	Tool bool
	// Whether a callback result can block the guarded action.
	Blocking bool
	// Whether shell hooks are unsupported for this point's return format.
	NoShell bool
}

// points maps hook point names to their execution policies.
var points = sync.OnceValue(func() map[string]Point {
	bounded := []string{PostToolCall, TransformTerminalOutput, TransformToolResult, TransformLLMOutput, PreLLMCall, PostLLMCall, PreAPIRequest,
		PostAPIRequest, APIRequestError, PreAuxiliaryCall, PostAuxiliaryCall, PreVerify, SessionStart, SessionOpen, SessionEnd, PostGatewayAdmission,
		PreCommand, PostCompaction, CompactionMarked, GatewayStartup, AccountExhausted, CronIncident, PreGatewayDispatch, AgentLoopStopped}
	all := []string{PreToolCall, PostToolCall, TransformTerminalOutput, TransformToolResult, TransformLLMOutput, PreLLMCall, PostLLMCall,
		StreamStart, StreamDelta, StreamEnd, InterimMessage, PreVerify, PreAPIRequest, PostAPIRequest, APIRequestError, PreAuxiliaryCall,
		PostAuxiliaryCall, TransformAPIErrorClassification, SessionStart, SessionOpen, SessionEnd, SessionFinalize, SessionReset, SessionMove,
		SessionDelete, SkillLifecycle,
		SubagentStart, SubagentProgress, SubagentStop, PreGatewayDispatch, PostGatewayAdmission, AgentLoopStopped, PreApprovalRequest, PostApprovalResponse,
		HumanInputRequest, HumanInputResolved, RoomMemberActivity, PreTranscription, KanbanTaskClaimed, KanbanTaskCompleted, KanbanTaskBlocked,
		KanbanWorkerSpawned, KanbanWorkerExited, KanbanWorkerStaleClaim, KanbanTaskUpdated, KanbanDispatchTick, GatewayPlatformEvent, PreCommand,
		PostCompaction, CompactionMarked, GatewayStartup, AccountExhausted, CronIncident}
	out := map[string]Point{}
	for _, name := range all {
		out[name] = Point{Name: name, Bounded: slices.Contains(bounded, name), FailClosed: name == PreToolCall,
			Tool: name == PreToolCall || name == PostToolCall, Blocking: name == PreToolCall, NoShell: name == TransformAPIErrorClassification}
	}
	return out
})

// Points returns all hook point names in sorted order.
func Points() []string {
	return slices.Sorted(maps.Keys(points()))
}

// PointOf returns the Point policy for name, or false if unknown.
func PointOf(name string) (Point, bool) {
	point, ok := points()[name]
	return point, ok
}

// Schema is the telemetry schema version included in observer payloads (except gateway platform events).
const Schema = "icebath.observer.v1"

// Event is a hook payload emitted at a specific hook point.
type Event interface {
	// Point returns the hook point name.
	Point() string
}

// called identifies events scoped to a call ID so concurrent runs for the same call are deduplicated.
type called interface {
	call() string
}

// Standard callback action directives. pre_command also supports Handled and Rewrite.
const (
	Block    = "block"
	Modify   = "modify"
	Approve  = "approve"
	Continue = "continue"
	Handled  = "handled"
	Rewrite  = "rewrite"
)

// Result contains the optional directive and overrides returned by a hook callback.
type Result struct {
	// Directive such as block, modify, approve, or continue.
	Action string
	// Reason, approval prompt, verification feedback, or user message.
	Message string
	// Tool argument overrides for modify actions.
	Args map[string]any
	// Rule key for remembering approval decisions, defaulting to the tool name.
	Rule string
	// Additional context injected into the pre_llm_call prompt.
	Context string
	// Replacement text for transform points, or nil to keep the original.
	Replace *string
	// Field overrides for points such as pre_transcription (model, language, prompt) or pre_command rewrites.
	Set map[string]string
	// Error classification override for transform_api_error_classification.
	Class *Classification
}

// Hook registers a single callback on a hook point.
type Hook struct {
	Point string
	// Unique callback identifier used for logging, timeout suppression, and failure tracking.
	Name string
	// Owning plugin name reported in hang warnings.
	Owner string
	// For transform_llm_output: buffers streamed output until the hook rewrites it.
	Hold bool
	Run  func(ctx context.Context, event Event) (*Result, error)
}

type Registrant interface {
	// Hooks returns the callbacks enabled for cfg.
	Hooks(cfg *config.Config) []Hook
}

// Consenter is implemented by registrants requiring user approval before running hooks, so an approval of every hook (such as
// HooksService.Accept) reaches them.
type Consenter interface {
	Accept(ctx context.Context, cfg *config.Config) error
}

type Registry struct {
	registrants []Registrant
	// Parent host for nested registries, or nil on the root host.
	host *Hooks
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Hooks(cfg *config.Config) []Hook {
	var hooks []Hook
	for _, registrant := range r.registrants {
		hooks = append(hooks, registrant.Hooks(cfg)...)
	}
	return hooks
}

// Accept grants consent for all configured hooks across registered Consenters.
func (r *Registry) Accept(ctx context.Context, cfg *config.Config) error {
	var errs []error
	for _, registrant := range r.registrants {
		if consenter, ok := registrant.(Consenter); ok {
			if err := consenter.Accept(ctx, cfg); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Host returns the parent Hooks instance for a nested registry.
func (r *Registry) Host() *Hooks {
	return r.host
}

// Close shuts down registered io.Closer registrants in reverse registration order.
func (r *Registry) Close() error {
	var errs []error
	for _, registrant := range slices.Backward(r.registrants) {
		if closer, ok := registrant.(io.Closer); ok {
			errs = append(errs, closer.Close())
		}
	}
	return errors.Join(errs...)
}

// Hooks dispatches lifecycle events to registered callbacks with timeout, suppression, and error tracking.
type Hooks struct {
	Registry
	mu sync.Mutex
	// Timed-out callbacks suppressed until the given deadline.
	suppressed map[slot]time.Time
	// Currently executing callbacks keyed by point, name, and call ID.
	running map[gate]*struct{}
	// Timed-out callback invocations still running in the background.
	abandoned map[slot]map[gate]bool
	// Failures already logged at warning level so repeats log at debug.
	reported map[failure]bool
	streams  streams
	// life ends when the process settles its hooks at shutdown, and end cancels it
	life context.Context
	end  context.CancelFunc
	// late counts session close and reset callbacks still running after their caller moved on
	late sync.WaitGroup
	// settled is set once Settle ran, after which no callback starts in the background
	settled bool
}

// slot identifies a callback on a specific hook point.
type slot struct{ point, name string }

// gate deduplicates concurrent invocations of a callback for the same call ID.
type gate struct {
	slot
	call  string
	named bool
}

type failure struct{ point, name, kind, message string }

const (
	// Duration to suppress a callback after it times out.
	suppression = 60 * time.Second
	// Maximum timed-out background goroutines allowed before treating a callback as hung.
	maxAbandoned = 3
	// Block reason used when a pre_tool_call callback times out or hangs.
	timeoutBlock = "A plugin hook on pre_tool_call timed out or is still running, so the call is blocked."
)

func New(cfg *config.Config) *Hooks {
	h := &Hooks{suppressed: map[slot]time.Time{}, running: map[gate]*struct{}{}, abandoned: map[slot]map[gate]bool{}, reported: map[failure]bool{}}
	h.life, h.end = context.WithCancel(context.Background())
	h.Registry.host = h
	h.streams.workers = map[slot]*worker{}
	hooksconfig.Register(cfg)
	return h
}

// Register adds a registrant and wires nested registries to this host.
func (h *Hooks) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = h
	}
	h.Registry.Register(registrant)
}

// off reports whether hooks are disabled (nil config or safe mode).
func off(cfg *config.Config) bool {
	return cfg == nil || cfg.GetBool(launchconfig.SafeMode)
}

// set returns active callbacks for point in registration order.
func (h *Hooks) set(cfg *config.Config, point string) []Hook {
	if h == nil || off(cfg) {
		return nil
	}
	var out []Hook
	for _, hook := range h.Registry.Hooks(cfg) {
		if hook.Point == point && hook.Run != nil {
			out = append(out, hook)
		}
	}
	return out
}

// Has reports whether at least one callback is registered on point.
func (h *Hooks) Has(cfg *config.Config, point string) bool {
	return len(h.set(cfg, point)) > 0
}

// Holds reports whether any transform_llm_output callback buffers streamed output.
func (h *Hooks) Holds(cfg *config.Config) bool {
	return slices.ContainsFunc(h.set(cfg, TransformLLMOutput), func(hook Hook) bool { return hook.Hold })
}

// Accept grants consent for all configured hooks unless safe mode is active.
func (h *Hooks) Accept(ctx context.Context, cfg *config.Config) error {
	if h == nil || off(cfg) {
		return nil
	}
	return h.Registry.Accept(ctx, cfg)
}

// Fire executes all callbacks for event.Point() in registration order and returns their non-nil results.
func (h *Hooks) Fire(ctx context.Context, cfg *config.Config, event Event) []Result {
	results, _ := h.fire(ctx, cfg, event)
	return results
}

// fire executes callbacks for event under the point's timeout and fail-closed policy, returning results and failure count.
func (h *Hooks) fire(ctx context.Context, cfg *config.Config, event Event) ([]Result, int) {
	hooks := h.set(cfg, event.Point())
	if len(hooks) == 0 {
		return nil, 0
	}
	point := points()[event.Point()]
	// Zero disables the callback timeout.
	limit := cfg.GetDuration(hooksconfig.CallbackTimeout)
	var results []Result
	failed := 0
	for _, hook := range hooks {
		if ctx.Err() != nil {
			break
		}
		var result *Result
		var err error
		if (point.Bounded || point.FailClosed) && limit > 0 {
			var skipped bool
			if result, skipped, err = h.bounded(ctx, point, hook, event, limit); skipped {
				failed++
				if point.FailClosed {
					results = append(results, Result{Action: Block, Message: timeoutBlock})
				}
				continue
			}
		} else {
			result, err = run(ctx, hook, event)
		}
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			failed++
			h.report(point.Name, hook.Name, event, err)
			if point.FailClosed {
				results = append(results, Result{Action: Block, Message: fmt.Sprintf("The plugin hook %s on %s failed with %s, so the call is blocked: %s",
					hook.Name, point.Name, kind(err), strs.Sentence(err.Error()))})
			}
			continue
		}
		if result != nil {
			results = append(results, *result)
		}
	}
	return results, failed
}

// run invokes hook.Run, converting panics into *Panic errors.
func run(ctx context.Context, hook Hook, event Event) (result *Result, err error) {
	if p, ok := event.(parted); ok {
		event = p.apart()
	}
	defer func() {
		if p := recover(); p != nil {
			result, err = nil, &Panic{Value: p}
		}
	}()
	return hook.Run(ctx, event)
}

// Panic wraps a panic value recovered from a hook callback.
type Panic struct{ Value any }

func (p *Panic) Error() string { return fmt.Sprint(p.Value) }

// bounded runs hook under limit in a goroutine, skipping suppressed, duplicate in-flight, or hung callbacks.
func (h *Hooks) bounded(ctx context.Context, point Point, hook Hook, event Event, limit time.Duration) (*Result, bool, error) {
	key := slot{point: point.Name, name: hook.Name}
	g := gate{slot: key}
	if c, ok := event.(called); ok {
		g.call = c.call()
		g.named = g.call != ""
	}
	token := &struct{}{}
	h.mu.Lock()
	until, suppressed := h.suppressed[key]
	if h.running[g] != nil || suppressed && until.After(time.Now()) {
		h.mu.Unlock()
		log.Warn().Msgf("Hook '%s' callback %s skipped after previous timeout or while still running", point.Name, hook.Name)
		return nil, true, nil
	}
	if hung := len(h.abandoned[key]); hung >= maxAbandoned {
		h.mu.Unlock()
		log.Warn().Msgf("Hook '%s' callback %s (%s) skipped: %s still running, so the plugin is hung. Fix or disable it (retried when a "+
			"worker finishes)", point.Name, hook.Name, hook.Owner, strs.Count(hung, "abandoned worker"))
		return nil, true, nil
	}
	delete(h.suppressed, key)
	h.running[g] = token
	h.mu.Unlock()
	type outcome struct {
		result *Result
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := run(ctx, hook, event)
		h.mu.Lock()
		if h.running[g] == token {
			delete(h.running, g)
			if hung := h.abandoned[key]; hung != nil {
				delete(hung, g)
				if len(hung) == 0 {
					delete(h.abandoned, key)
				}
			}
		}
		h.mu.Unlock()
		done <- outcome{result, err}
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case o := <-done:
		return o.result, false, o.err
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case <-timer.C:
	}
	h.mu.Lock()
	h.suppressed[key] = time.Now().Add(suppression)
	if h.running[g] == token {
		if h.abandoned[key] == nil {
			h.abandoned[key] = map[gate]bool{}
		}
		h.abandoned[key][g] = true
	}
	h.mu.Unlock()
	log.Warn().Msgf("Hook '%s' callback %s timed out after %gs, skipping", point.Name, hook.Name, limit.Seconds())
	return nil, true, nil
}

// report logs each distinct callback failure once at warning level and subsequent repeats at debug level.
func (h *Hooks) report(point, name string, event Event, err error) {
	key := failure{point: point, name: name, kind: kind(err), message: err.Error()}
	h.mu.Lock()
	seen := h.reported[key]
	h.reported[key] = true
	h.mu.Unlock()
	if seen {
		log.Debug().Msgf("Hook '%s' callback %s raised again: %v", point, name, err)
		return
	}
	provided := strings.Join(Fields(event), ", ")
	if provided == "" {
		provided = "no fields"
	}
	log.Warn().Msgf("Hook '%s' callback %s raised: %v (hook provides: %s, and subsequent identical failures are logged at DEBUG)", point, name,
		err, provided)
}

// Fields returns the sorted JSON field names of event.
func Fields(event Event) []string {
	return slices.Sorted(maps.Keys(Payload(event)))
}

// Payload serializes event to a JSON object map with telemetry_schema_version (except for GatewayPlatformEvent),
// returning nil on failure.
func Payload(event Event) map[string]any {
	data, err := json.Marshal(event)
	if err != nil {
		return nil
	}
	var fields map[string]any
	if json.Unmarshal(data, &fields) != nil || fields == nil {
		return nil
	}
	if _, set := fields["telemetry_schema_version"]; !set && event.Point() != GatewayPlatformEvent {
		fields["telemetry_schema_version"] = Schema
	}
	return fields
}

// kind returns the unqualified type name of err.
func kind(err error) string {
	name := strings.TrimLeft(fmt.Sprintf("%T", err), "*")
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	return name
}
