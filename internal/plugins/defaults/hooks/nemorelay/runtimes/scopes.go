package runtimes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
)

// What the host keeps of one session: the runtime its scope was opened in, the session that started it for a subagent's, its turns and
// model requests with a scope there, and when its next segment starts
type session struct {
	// One step of the session's scopes at a time
	mu sync.Mutex
	// Runtime its scope was opened in, by the count of runtimes started; 0 for none
	generation int
	// Session and turn that started it, for a subagent's
	parent, parentTurn string
	platform, cwd      string
	// Turns running with Relay, and those of them with a scope in the runtime
	running map[string]bool
	turns   map[string]bool
	// Model requests with a scope, by request, each with its turn. Those an exchange on the wire carried. What the hooks saw of each
	// request
	calls     map[string]string
	exchanged map[string]bool
	views     map[string]any
	// Turns of the segment so far, a new segment owed once the session is compacted, and a close owed once its turns end
	segmentTurns int
	rotate       bool
	closing      bool
}

// The session of the id, made when missing
func (h *Host) sessionOf(id string) *session {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	if s == nil {
		s = &session{running: map[string]bool{}, turns: map[string]bool{}, calls: map[string]string{}, exchanged: map[string]bool{},
			views: map[string]any{}}
		h.sessions[id] = s
	}
	return s
}

// The session of the id, nil when the host keeps none
func (h *Host) lookup(id string) *session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[id]
}

func (h *Host) current() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.generation
}

// One step of a session's scopes, bounded by the step limit: whether it went through. One that failed or ran out of time is said once for
// the session, and the session goes on without its span
func (h *Host) step(ctx context.Context, child *bridge.Child, id, method string, params, result any) bool {
	limit := h.settings().GetDuration(nemorelayconfig.ScopeTimeout)
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	defer cancel()
	err := child.Call(bounded, method, params, result)
	switch {
	case err == nil:
		return true
	case errors.Is(bounded.Err(), context.DeadlineExceeded):
		h.mu.Lock()
		h.counts.Lost++
		h.mu.Unlock()
		h.once("slow:"+id, fmt.Sprintf("A step of NeMo Relay took longer than %v, so its span is lost and the session goes on: %s.", limit, method))
	default:
		h.once("step:"+id+":"+method, fmt.Sprintf("NeMo Relay could not take a step of a session, which goes on without it: %s: %v", method, err))
	}
	return false
}

// Opens the session's scope in the runtime running now unless it is open there, the session that started it first: whether it is open
func (h *Host) opened(ctx context.Context, child *bridge.Child, id string, s *session) bool {
	generation := h.current()
	if s.generation == generation {
		return true
	}
	if s.parent != "" {
		if parent := h.lookup(s.parent); parent != nil && parent.generation != generation {
			h.opened(ctx, child, s.parent, parent)
		}
	}
	params := bridge.SessionOpen{Session: id, Parent: s.parent, ParentTurn: s.parentTurn, At: epoch(time.Now()),
		Metadata: map[string]any{"icebath.execution_surface": cmp.Or(s.platform, "unknown"), "icebath.profile": h.Profile}}
	if s.cwd != "" {
		params.Input = map[string]any{"cwd": s.cwd}
	}
	if !h.step(ctx, child, id, bridge.MethodSessionOpen, params, nil) {
		return false
	}
	s.generation, s.turns, s.calls, s.segmentTurns, s.rotate = generation, map[string]bool{}, map[string]string{}, 0, false
	return true
}

// The runtime a managed call of the session runs in, with the session's scope open there, and whether the turn has a scope. nil while
// Relay runs no plugin that manages calls, the runtime is not running, or the session's turn runs without Relay
func (h *Host) managing(ctx context.Context, id, turn string) (*bridge.Child, bool) {
	child := h.ready(ctx, h.settings().GetDuration(nemorelayconfig.ScopeTimeout))
	if child == nil {
		return nil, false
	}
	h.mu.Lock()
	managed := h.activated.Managed
	skipped := h.skipped[turn]
	h.mu.Unlock()
	if !managed || skipped {
		return nil, false
	}
	s := h.sessionOf(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !h.opened(ctx, child, id, s) {
		return nil, false
	}
	return child, s.turns[turn]
}

// Notes that an exchange on the wire carried the model request, so its hooks record it no more
func (h *Host) exchanged(id, request string) {
	if s := h.lookup(id); s != nil && request != "" {
		s.mu.Lock()
		s.exchanged[request] = true
		s.mu.Unlock()
	}
}

// A turn starts: the session's scope opened, a new segment begun when one is owed, the turn's scope pushed. A turn of a session that runs
// another turn now runs without Relay, as alpha ran it
func (r *Runtimes) Prompted(ctx context.Context, cfg *config.Config, e hooks.Prompt) {
	h := r.Of(cfg)
	if h == nil || e.Session == "" || e.Turn == "" {
		return
	}
	s := h.sessionOf(e.Session)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.running) > 0 {
		h.mu.Lock()
		h.skipped[e.Turn] = true
		h.mu.Unlock()
		log.Warn().Str("session", e.Session).Msg("A turn of a session that runs another turn now runs without NeMo Relay")
		return
	}
	s.running[e.Turn] = true
	child := h.ready(ctx, cfg.GetDuration(nemorelayconfig.ScopeTimeout))
	if child == nil {
		return
	}
	s.platform, s.cwd = e.Platform, hooks.TurnOf(ctx).Cwd
	if e.Parent != nil && s.parent == "" {
		s.parent = *e.Parent
	}
	if !h.opened(ctx, child, e.Session, s) {
		return
	}
	reason := ""
	if s.rotate && cfg.GetBool(nemorelayconfig.RotateOnCompaction) {
		reason = "compaction"
	} else if most := cfg.GetInt(nemorelayconfig.SegmentLength); most > 0 && s.segmentTurns >= most {
		reason = "max_turns"
	}
	if reason != "" {
		params := bridge.SessionRotate{Session: e.Session, Reason: reason, At: epoch(time.Now())}
		if s.cwd != "" {
			params.Input = map[string]any{"cwd": s.cwd}
		}
		if !h.step(ctx, child, e.Session, bridge.MethodSessionRotate, params, nil) {
			return
		}
		s.turns, s.calls, s.segmentTurns, s.rotate = map[string]bool{}, map[string]string{}, 0, false
	}
	params := bridge.TurnBegin{Session: e.Session, Turn: e.Turn, At: epoch(time.Now()), Metadata: map[string]any{
		"icebath.execution_surface": cmp.Or(e.Platform, "unknown"), "icebath.task_id": e.Task, "icebath.model": e.Model, "icebath.first_turn": e.First}}
	if s.cwd != "" {
		params.Input = map[string]any{"cwd": s.cwd}
	}
	if h.step(ctx, child, e.Session, bridge.MethodTurnBegin, params, nil) {
		s.turns[e.Turn] = true
	}
}

// A turn ended however it ended: its model requests still open closed and its scope popped with the outcome, the segment counted, and a
// close owed to the session made once its last turn ended
func (r *Runtimes) TurnEnded(ctx context.Context, cfg *config.Config, e hooks.TurnEnded) {
	h := r.Host(cfg.Profile())
	if h == nil || e.Session == "" {
		return
	}
	h.mu.Lock()
	skipped := h.skipped[e.Turn]
	delete(h.skipped, e.Turn)
	h.mu.Unlock()
	s := h.lookup(e.Session)
	if skipped || s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running[e.Turn] {
		return
	}
	delete(s.running, e.Turn)
	outcome := "success"
	switch {
	case e.Interrupted:
		outcome = "cancelled"
	case e.Failed:
		outcome = "failed"
	}
	child := h.alive()
	if child != nil && s.turns[e.Turn] && s.generation == h.current() {
		h.step(ctx, child, e.Session, bridge.MethodTurnEnd, bridge.TurnEnd{Session: e.Session, Turn: e.Turn, Outcome: outcome, At: epoch(time.Now())},
			nil)
	}
	delete(s.turns, e.Turn)
	for request, turn := range s.calls {
		if turn == e.Turn {
			delete(s.calls, request)
			delete(s.exchanged, request)
			delete(s.views, request)
		}
	}
	s.segmentTurns++
	if s.closing && len(s.running) == 0 {
		h.shut(ctx, e.Session, s, "deferred")
	}
}

// The runtime running now, nil while none does. Never starts one
func (h *Host) alive() *bridge.Child {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.child != nil && h.child.Alive() {
		return h.child
	}
	return nil
}

// A model request of a turn is about to go out: its scope pushed once, whatever attempts it takes
func (r *Runtimes) Requested(ctx context.Context, cfg *config.Config, e hooks.APIRequest) {
	h := r.Of(cfg)
	if h == nil || e.Session == "" || e.ID == "" {
		return
	}
	s := h.lookup(e.Session)
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running[e.Turn] {
		return
	}
	s.views[e.ID] = e.Body
	h.begin(ctx, e.Session, s, e.Turn, e.ID, "primary")
}

// Pushes the scope of a model request under its turn, or its session when the turn has none, unless it is open
func (h *Host) begin(ctx context.Context, id string, s *session, turn, request, role string) {
	if _, open := s.calls[request]; open {
		return
	}
	child := h.alive()
	if child == nil || !h.opened(ctx, child, id, s) {
		return
	}
	params := bridge.CallBegin{Session: id, Request: request, Role: role, At: epoch(time.Now())}
	if s.turns[turn] {
		params.Turn = turn
	}
	if h.step(ctx, child, id, bridge.MethodCallBegin, params, nil) {
		s.calls[request] = turn
	}
}

// A model request was answered: the attempt recorded when no exchange on the wire carried it, the request's scope closed with what came of
// it
func (r *Runtimes) Answered(ctx context.Context, cfg *config.Config, e hooks.APIResponse) {
	h := r.Of(cfg)
	if h == nil || e.Session == "" {
		return
	}
	output := map[string]any{"outcome": "success", "model": e.Model, "provider": e.Provider, "response_model": e.Answering, "api_mode": e.Mode,
		"usage": e.Usage, "cost": e.Cost, "duration": e.Duration}
	if e.Finish != nil {
		output["finish_reason"] = *e.Finish
	}
	h.attempted(ctx, e.Session, e.ID, e.Turn, operation(e.Mode, e.Provider), e.Model, e.Body, "", e.Started, e.Finished, output, true)
}

// A model request failed: the attempt recorded when no exchange on the wire carried it, the request's scope closed once it is not tried
// again
func (r *Runtimes) RequestFailed(ctx context.Context, cfg *config.Config, e hooks.APIError) {
	h := r.Of(cfg)
	if h == nil || e.Session == "" {
		return
	}
	final := !e.Retryable || e.Retries >= e.MaxRetries
	output := map[string]any{"outcome": "failed", "model": e.Model, "provider": e.Provider, "api_mode": e.Mode, "error_class": cmp.Or(deref(e.Reason),
		e.Error.Type), "retries": e.Retries}
	h.attempted(ctx, e.Session, e.ID, e.Turn, operation(e.Mode, e.Provider), e.Model, nil, e.Error.Type+": "+e.Error.Message, e.Started, e.Finished, output,
		final)
}

// A helper model's call is about to go out: its scope pushed once under the turn it runs in, or under its session
func (r *Runtimes) HelperAsked(ctx context.Context, cfg *config.Config, e hooks.AuxRequest) {
	h := r.Of(cfg)
	if h == nil || e.Session == "" || e.ID == "" {
		return
	}
	if h.ready(ctx, cfg.GetDuration(nemorelayconfig.ScopeTimeout)) == nil {
		return
	}
	s := h.sessionOf(e.Session)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.views[e.ID] = e.Body
	h.begin(ctx, e.Session, s, e.Turn, e.ID, "auxiliary:"+cmp.Or(e.Job, "unknown"))
}

// A helper model's call was answered or failed: the attempt recorded when no exchange on the wire carried it, the call's scope closed once
// it was answered. A failed one stays open for the next route it is tried on, and closes with its turn or session
func (r *Runtimes) HelperAnswered(ctx context.Context, cfg *config.Config, e hooks.AuxResponse) {
	h := r.Of(cfg)
	if h == nil || e.Session == "" {
		return
	}
	output := map[string]any{"outcome": "success", "model": e.Model, "provider": e.Provider, "api_mode": e.Mode, "auxiliary_task": e.Job,
		"retry_count": e.Retries, "usage": e.Usage, "cost": e.Cost}
	failure := ""
	if e.Error != nil {
		output["outcome"], output["error_class"] = "failed", deref(e.ErrorType)
		failure = *e.Error
	}
	if e.Answering != nil {
		output["response_model"] = *e.Answering
	}
	h.attempted(ctx, e.Session, e.ID, e.Turn, operation(e.Mode, e.Provider), e.Model, e.Body, failure, e.Started, e.Finished, output, e.Error == nil)
}

// What came of an attempt of a model request: recorded as it went when no exchange carried it, the request's scope closed when final
func (h *Host) attempted(ctx context.Context, id, request, turn, operation, model string, response any, failure string, started, finished float64,
	output map[string]any, final bool) {
	s := h.lookup(id)
	child := h.alive()
	if s == nil || child == nil || request == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, open := s.calls[request]; !open || s.generation != h.current() {
		return
	}
	if !s.exchanged[request] {
		record := bridge.ModelRecord{Session: id, Request: request, Operation: operation, Model: model, Content: s.views[request], Response: response,
			Error: failure, Started: started, Ended: finished}
		if s.turns[turn] {
			record.Turn = turn
		}
		h.step(ctx, child, id, bridge.MethodModelRecord, record, nil)
	}
	delete(s.exchanged, request)
	if !final {
		return
	}
	h.step(ctx, child, id, bridge.MethodCallEnd, bridge.CallEnd{Session: id, Request: request, Output: output, At: epoch(time.Now())}, nil)
	delete(s.calls, request)
	delete(s.views, request)
}

// A subagent is about to start: its session's scope opens under the turn that started it, on the subagent's first turn
func (r *Runtimes) SubagentStarted(ctx context.Context, cfg *config.Config, e hooks.SubagentStarted) {
	h := r.Of(cfg)
	if h == nil || e.ChildSession == nil || e.Parent == nil || *e.ChildSession == *e.Parent {
		return
	}
	s := h.sessionOf(*e.ChildSession)
	s.mu.Lock()
	s.parent, s.parentTurn = *e.Parent, e.ParentTurn
	s.mu.Unlock()
}

// A subagent finished: its session's scope closes
func (r *Runtimes) SubagentStopped(ctx context.Context, cfg *config.Config, e hooks.SubagentStopped) {
	if e.ChildSession != nil {
		r.Closed(ctx, cfg, "subagent_stop", *e.ChildSession)
	}
}

// A session's context was compacted: a mark of it in the session, and a new segment owed, or the session it came from closed once its turn
// ended when the conversation went on in a new one, as the settings ask
func (r *Runtimes) Compacted(ctx context.Context, cfg *config.Config, e hooks.Compacted) {
	h := r.Of(cfg)
	if h == nil || e.Session == "" {
		return
	}
	if s := h.lookup(e.Session); s != nil {
		if child := h.alive(); child != nil {
			s.mu.Lock()
			if s.generation == h.current() {
				data := map[string]any{"kind": e.Kind, "reason": e.Reason, "before_tokens": e.Before, "after_tokens": e.After,
					"messages_removed": e.Removed}
				if e.Old != "" {
					data["old_session_id"] = e.Old
				}
				h.step(ctx, child, e.Session, bridge.MethodMark, bridge.Mark{Session: e.Session, Name: "icebath.compaction", Data: data,
					At: epoch(time.Now())}, nil)
			}
			s.mu.Unlock()
		}
	}
	if !cfg.GetBool(nemorelayconfig.RotateOnCompaction) {
		return
	}
	if e.Old != "" && e.Old != e.Session {
		r.Closed(ctx, cfg, "compaction", e.Old)
		return
	}
	s := h.sessionOf(e.Session)
	s.mu.Lock()
	s.rotate = true
	s.mu.Unlock()
}

// Sessions ended for good: each one's scope closed with what it left open, at once, or once its turns ended
func (r *Runtimes) Closed(ctx context.Context, cfg *config.Config, reason string, ids ...string) {
	h := r.Host(cfg.Profile())
	if h == nil {
		return
	}
	for _, id := range ids {
		s := h.lookup(id)
		if s == nil {
			continue
		}
		s.mu.Lock()
		if len(s.running) > 0 {
			s.closing = true
		} else {
			h.shut(ctx, id, s, reason)
		}
		s.mu.Unlock()
	}
}

// Closes the session's scope in the runtime it was opened in, when that one still runs, and forgets the session. The caller holds its lock
func (h *Host) shut(ctx context.Context, id string, s *session, reason string) {
	if child := h.alive(); child != nil && s.generation == h.current() && s.generation > 0 {
		h.step(ctx, child, id, bridge.MethodSessionClose, bridge.SessionClose{Session: id, Output: map[string]any{"reason": reason}, At: epoch(time.Now())},
			nil)
	}
	h.mu.Lock()
	if h.sessions[id] == s {
		delete(h.sessions, id)
	}
	h.mu.Unlock()
}

// Instant in seconds since the epoch, as the bridge takes times
func epoch(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}

// Text a pointer holds, empty for nil
func deref(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}
