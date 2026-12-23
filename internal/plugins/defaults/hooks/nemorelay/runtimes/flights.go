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

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/acp"
)

// flight tracks one managed call, its context, and its execution state.
type flight struct {
	id  string
	ctx context.Context

	mu sync.Mutex
	// Set when icebath falls back without Relay, so late callbacks are rejected.
	gone bool
	// Closed when the bridge starts icebath's side and when that work finishes.
	began, done chan struct{}
	start, end  sync.Once

	// Tool execution callback and output.
	run func(ctx context.Context, args map[string]any) string
	// Data-use restrictions forwarded to plugins with the tool result.
	uses   []string
	result string

	// State for a model request.
	model *exchange
}

// fly registers a new managed call on the host.
func (h *Host) fly(ctx context.Context) *flight {
	id := make([]byte, 12)
	rand.Read(id)
	f := &flight{id: hex.EncodeToString(id), ctx: ctx, began: make(chan struct{}), done: make(chan struct{})}
	h.mu.Lock()
	h.flights[f.id] = f
	h.mu.Unlock()
	return f
}

// land removes a completed call from the host.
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

// begin marks icebath's side as started once, rejecting late or duplicate callbacks.
func (f *flight) begin() *acp.Error {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.gone:
		return callbackFailure("icebath fell back without NeMo Relay for this call.", map[string]any{"gone": true})
	case f.begun():
		return callbackFailure("A NeMo Relay plugin asked to run a call again, and icebath runs each call once.", map[string]any{"again": true})
	}
	f.start.Do(func() { close(f.began) })
	return nil
}

// finish marks icebath's initial execution as complete.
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

// abandon detaches Relay before execution starts, and reports false once execution started.
func (f *flight) abandon() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.begun() {
		return false
	}
	f.gone = true
	return true
}

// callbackFailure builds an ACP error flagged as originating from icebath's callback.
func callbackFailure(message string, data map[string]any) *acp.Error {
	if data == nil {
		data = map[string]any{}
	}
	data["callback"] = true
	return &acp.Error{Code: bridge.CodeCallback, Message: message, Data: data}
}

// callbacked reports whether err is a callback failure returned by icebath.
func callbacked(err error) bool {
	failure, ok := errors.AsType[*acp.Error](err)
	if !ok {
		return false
	}
	data, _ := failure.Data.(map[string]any)
	callback, _ := data["callback"].(bool)
	return callback
}

// gaveUp records why icebath proceeded without a bridge response.
type gaveUp string

// await waits for the bridge response with no timeout during execution and PluginTimeout before and after.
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
				return gaveUp(fmt.Sprintf("plugins delayed the call for %v before execution", limit)), nil
			}
			return gaveUp(fmt.Sprintf("plugins delayed the call for %v after execution", limit)), nil
		case <-child.Done():
			if f.abandon() {
				return "runtime exited before execution", nil
			}
			<-f.done
			return "runtime exited during execution", nil
		case <-ctx.Done():
			f.abandon()
			return "", ctx.Err()
		}
	}
}

// calls maps monitoring event kinds to display labels, built on first use.
var calls = sync.OnceValue(func() map[string]string {
	return map[string]string{"tool": "tool call", "model": "model request", "stream": "streamed reply"}
})

// fellBack logs one fallback warning per session and reports it to monitoring.
func (h *Host) fellBack(session, kind string, why gaveUp) {
	h.mu.Lock()
	h.counts.Fallbacks++
	h.mu.Unlock()
	h.once("fallback:"+session+":"+string(why), fmt.Sprintf("A %s in this session proceeded without NeMo Relay: %s.", calls()[kind], why))
	h.runtimes.tell(monitoring.Event{Name: HappeningFallback, Cause: monitoring.Classify(string(why)), Labels: map[string]string{"kind": kind,
		"profile": h.Profile}})
}

// refused counts a plugin refusal and reports it to monitoring.
func (h *Host) refused(kind, message string) {
	h.mu.Lock()
	h.counts.Refusals++
	h.mu.Unlock()
	h.moved()
	log.Info().Str("profile", h.Profile).Str("kind", kind).Msg("NeMo Relay plugin refused a call: " + message)
	h.runtimes.tell(monitoring.Event{Name: HappeningRefused, Cause: monitoring.Refused, Labels: map[string]string{"kind": kind,
		"profile": h.Profile}})
}

// Tool runs a tool call through the Relay pipeline so plugins can inspect, modify, refuse, or replace it.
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
	// Forward turn data-use restrictions since the model generated args from turn context.
	if len(turn.DataUse) > 0 {
		params.Metadata["data_use"] = turn.DataUse
	}
	if opened {
		params.Turn = turn.ID
	}
	h.mu.Lock()
	h.counts.Tools++
	h.mu.Unlock()
	h.moved()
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
		// Ignore late refusals after the tool already ran.
		return ran()
	case out.Refused:
		h.refused("tool", out.Message)
		return tools.ErrorResult(fmt.Errorf("NeMo Relay plugin blocked the %s call before execution: %s", def.Label(), strings.TrimSuffix(out.Message,
			".")+"."))
	case (out.Post != "" || out.Same) && f.abandon():
		h.fellBack(sessionID, "tool", "plugins returned the tool's result without running it")
		return unmanaged()
	case out.Post != "":
		h.once("post:"+sessionID, "A NeMo Relay plugin failed after the tool ran, so the tool result was used: "+out.Post)
		return ran()
	case out.Same:
		return ran()
	}
	if !f.abandon() {
		// Wait for the running tool to finish before returning the plugin result.
		ran()
	}
	return out.Result
}

// tool executes the tool once with the arguments provided by Relay.
func (f *flight) tool(args map[string]any) (any, error) {
	if f.run == nil {
		return nil, callbackFailure("This call is not a tool call.", nil)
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

// Request dispatches bridge callbacks for an active managed call on the host.
func (c *callbacks) Request(ctx context.Context, method string, params json.RawMessage) (any, error) {
	var named struct {
		Exec string `json:"exec"`
	}
	if err := json.Unmarshal(params, &named); err != nil {
		return nil, acp.InvalidParams(err.Error())
	}
	f := c.host.flight(named.Exec)
	if f == nil {
		return nil, callbackFailure("No active call matches that execution ID.", map[string]any{"gone": true})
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

// Notification tells the Runtimes listeners that the runtime heard plugin events since icebath last read its status.
func (c *callbacks) Notification(_ context.Context, method string, _ json.RawMessage) {
	if method == bridge.MethodChanged {
		c.host.moved()
	}
}
