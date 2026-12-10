package runtimes

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/acp"
)

// One managed call under way: icebath's side of it, which runs when the bridge asks and under the call's own context whatever becomes of
// the bridge's request, and what it gave
type flight struct {
	id  string
	ctx context.Context

	mu sync.Mutex
	// icebath went on without Relay, so an ask that comes later is refused
	gone bool
	// Closed as the bridge first asks icebath's side to run, and once that side finished what it was first asked
	began, done chan struct{}
	start, end  sync.Once

	// Of a tool call: what runs the tool, and what it gave
	run func(ctx context.Context, args map[string]any) string
	// Data use limits of what the call read and gave, which the plugins are told with its result
	uses   []string
	result string

	// Of a model request
	model *exchange
}

// Starts a flight of the host, found by its id while it is under way
func (h *Host) fly(ctx context.Context) *flight {
	id := make([]byte, 12)
	rand.Read(id)
	f := &flight{id: hex.EncodeToString(id), ctx: ctx, began: make(chan struct{}), done: make(chan struct{})}
	h.mu.Lock()
	h.flights[f.id] = f
	h.mu.Unlock()
	return f
}

// Ends the flight
func (h *Host) land(f *flight) {
	h.mu.Lock()
	delete(h.flights, f.id)
	h.mu.Unlock()
}

func (h *Host) flight(id string) *flight {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.flights[id]
}

// Marks icebath's side begun, once: nil when it may run, otherwise the refusal of an ask after icebath went on without Relay or of a second
// ask, as icebath runs the side of a call once
func (f *flight) begin() *acp.Error {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.gone:
		return callbackFailure("icebath went on without NeMo Relay for this call.", map[string]any{"gone": true})
	case f.begun():
		return callbackFailure("icebath runs a call once, and a NeMo Relay plugin asked for it again.", map[string]any{"again": true})
	}
	f.start.Do(func() { close(f.began) })
	return nil
}

// Marks icebath's side as done with what it was first asked
func (f *flight) finish() {
	f.end.Do(func() { close(f.done) })
}

func (f *flight) begun() bool {
	select {
	case <-f.began:
		return true
	default:
		return false
	}
}

// Lets go of Relay for the call before icebath's side began: whether it did, false once that side runs
func (f *flight) abandon() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.begun() {
		return false
	}
	f.gone = true
	return true
}

// Refusal of an ask of icebath's side, which the bridge raises as the callback's
func callbackFailure(message string, data map[string]any) *acp.Error {
	if data == nil {
		data = map[string]any{}
	}
	data["callback"] = true
	return &acp.Error{Code: bridge.CodeCallback, Message: message, Data: data}
}

// Whether the bridge answered a managed call with the failure of icebath's own side
func callbacked(err error) bool {
	failure, ok := errors.AsType[*acp.Error](err)
	if !ok {
		return false
	}
	data, _ := failure.Data.(map[string]any)
	callback, _ := data["callback"].(bool)
	return callback
}

// Why icebath went on without the bridge's answer, empty when it came
type gaveUp string

// Waits for the bridge's answer to the managed call: no limit while icebath's side runs, the plugin wait limit before it began and after it
// finished, and none at all once the runtime ended. What the bridge answered, or why icebath went on without it
func (h *Host) await(ctx context.Context, f *flight, child *bridge.Child, ask func(ctx context.Context) error) (gaveUp, error) {
	limit := h.settings().GetDuration(nemorelayconfig.PluginTimeout)
	answer := make(chan error, 1)
	asking, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	go func() { answer <- ask(asking) }()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	began, done := f.began, f.done
	for {
		select {
		case err := <-answer:
			return "", err
		case <-began:
			began = nil
			timer.Stop()
		case <-done:
			done = nil
			timer.Reset(limit)
		case <-timer.C:
			if f.abandon() {
				return gaveUp(fmt.Sprintf("the plugins held it for %v before it ran", limit)), nil
			}
			return gaveUp(fmt.Sprintf("the plugins held it for %v after it ran", limit)), nil
		case <-child.Done():
			if f.abandon() {
				return "the runtime ended before it ran", nil
			}
			<-f.done
			return "the runtime ended while it ran", nil
		case <-ctx.Done():
			f.abandon()
			return "", ctx.Err()
		}
	}
}

// Kinds of managed call, by the word Monitoring tells them by, with what a user reads of each
var calls = map[string]string{"tool": "tool call", "model": "model request", "stream": "streamed reply"}

// Says once for the session that a call of the kind went on without Relay, counted and told to Monitoring
func (h *Host) fellBack(session, kind string, why gaveUp) {
	h.mu.Lock()
	h.counts.Fallbacks++
	h.mu.Unlock()
	h.once("fallback:"+session+":"+string(why), fmt.Sprintf("A %s of a session went on without NeMo Relay: %s.", calls[kind], why))
	h.runtimes.tell(monitoring.Event{Name: HappeningFallback, Cause: monitoring.Classify(string(why)), Labels: map[string]string{"kind": kind,
		"profile": h.Profile}})
}

// Says a refusal of a plugin, counted and told to Monitoring
func (h *Host) refused(kind, message string) {
	h.mu.Lock()
	h.counts.Refusals++
	h.mu.Unlock()
	log.Info().Str("profile", h.Profile).Str("kind", kind).Msg("A NeMo Relay plugin refused a call: " + message)
	h.runtimes.tell(monitoring.Event{Name: HappeningRefused, Cause: monitoring.Refused, Labels: map[string]string{"kind": kind,
		"profile": h.Profile}})
}

// Runs one tool call through the tool pipeline of Relay: the plugins see the call, may change its arguments, refuse it or answer in its
// place, and the call runs icebath's own pipeline, the hooks set on tool calls among it, on the arguments they leave
func (r *Runtimes) Tool(ctx context.Context, def tools.Def, call *tools.Call, next func(ctx context.Context, args map[string]any) string) string {
	unmanaged := func() string { return next(ctx, nil) }
	if call.Env == nil {
		return unmanaged()
	}
	h := r.Of(call.Env.Config)
	turn := hooks.TurnOf(ctx)
	sessionID := call.SessionID
	if sessionID == "" {
		sessionID = turn.Session
	}
	if h == nil || sessionID == "" {
		return unmanaged()
	}
	child, opened := h.managing(ctx, sessionID, turn.ID)
	if child == nil {
		return unmanaged()
	}
	f := h.fly(ctx)
	defer h.land(f)
	f.run = func(ctx context.Context, args map[string]any) string {
		if args != nil && !maps.EqualFunc(args, call.Args, func(a, b any) bool { return reflect.DeepEqual(a, b) }) {
			call.Trace = append(call.Trace, map[string]any{"source": "nemo_relay"})
		}
		result := next(ctx, args)
		uses := slices.Concat(turn.DataUse, call.DataUse)
		slices.Sort(uses)
		f.uses = slices.Compact(uses)
		return result
	}
	args := call.Args
	if args == nil {
		args = map[string]any{}
	}
	params := bridge.ToolExecute{Exec: f.id, Session: sessionID, Tool: call.Name, Call: call.ToolCallID, Args: args,
		Metadata: map[string]any{"task_id": turn.Task, "turn_id": turn.ID, "api_request_id": turn.Request, "tool_call_id": call.ToolCallID}}
	// The model wrote the arguments from what the turn handed it, so they carry its data use limits
	if len(turn.DataUse) > 0 {
		params.Metadata["data_use"] = turn.DataUse
	}
	if opened {
		params.Turn = turn.ID
	}
	h.mu.Lock()
	h.counts.Tools++
	h.mu.Unlock()
	var out bridge.ToolExecuted
	why, err := h.await(ctx, f, child, func(ctx context.Context) error { return child.Call(ctx, bridge.MethodToolExecute, params, &out) })
	ran := func() string {
		<-f.done
		return f.result
	}
	switch {
	case why != "":
		h.fellBack(sessionID, "tool", why)
		if f.begun() {
			return ran()
		}
		return unmanaged()
	case err != nil && ctx.Err() != nil:
		if f.begun() {
			return ran()
		}
		return tools.ErrorResult(ctx.Err())
	case err != nil:
		if !callbacked(err) {
			h.fellBack(sessionID, "tool", gaveUp(strings.TrimSuffix(err.Error(), ".")))
		}
		if f.begun() {
			return ran()
		}
		return unmanaged()
	case out.Refused && !f.abandon():
		// A refusal of a call that ran all the same is none: what the tool gave stands
		return ran()
	case out.Refused:
		h.refused("tool", out.Message)
		return tools.ErrorResult(fmt.Errorf("A NeMo Relay plugin stopped the %s call before it ran: %s", def.Label(), strings.TrimSuffix(out.Message,
			".")+"."))
	case (out.Post != "" || out.Same) && f.abandon():
		h.fellBack(sessionID, "tool", "the plugins kept the tool's own result without running it")
		return unmanaged()
	case out.Post != "":
		h.once("post:"+sessionID, "A NeMo Relay plugin failed after a tool ran, so the tool's own result was kept: "+out.Post)
		return ran()
	case out.Same:
		return ran()
	}
	if !f.abandon() {
		// The tool ran: it ends before the plugins' result takes the place of its own
		ran()
	}
	return out.Result
}

// Runs the tool on the arguments Relay leaves, once, under the call's own context
func (f *flight) tool(args map[string]any) (any, error) {
	if f.run == nil {
		return nil, callbackFailure("The call is no tool call.", nil)
	}
	if refused := f.begin(); refused != nil {
		return nil, refused
	}
	defer f.finish()
	if args == nil {
		args = map[string]any{}
	}
	f.result = f.run(f.ctx, args)
	return map[string]any{"result": f.result, "data_use": f.uses}, nil
}

// Answers what the bridge asks of icebath's side of a managed call of the host
func (c *callbacks) Request(ctx context.Context, method string, params json.RawMessage) (any, error) {
	var named struct {
		Exec string `json:"exec"`
	}
	if err := json.Unmarshal(params, &named); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	f := c.host.flight(named.Exec)
	if f == nil {
		return nil, callbackFailure("No call of that id is under way.", map[string]any{"gone": true})
	}
	switch method {
	case bridge.MethodToolRun:
		var asked bridge.ToolRun
		if err := json.Unmarshal(params, &asked); err != nil {
			return nil, acp.InvalidParams(err.Error())
		}
		return f.tool(asked.Args)
	case bridge.MethodModelSend:
		var asked bridge.ModelSend
		if err := json.Unmarshal(params, &asked); err != nil {
			return nil, acp.InvalidParams(err.Error())
		}
		return f.sent(asked)
	case bridge.MethodModelOpen:
		var asked bridge.ModelSend
		if err := json.Unmarshal(params, &asked); err != nil {
			return nil, acp.InvalidParams(err.Error())
		}
		return f.opened(asked)
	case bridge.MethodModelNext:
		return f.following(ctx)
	case bridge.MethodModelYield:
		var asked bridge.ModelYield
		if err := json.Unmarshal(params, &asked); err != nil {
			return nil, acp.InvalidParams(err.Error())
		}
		return f.yielded(asked.Chunk)
	}
	return nil, acp.MethodNotFound(method)
}

func (c *callbacks) Notification(context.Context, string, json.RawMessage) {}
