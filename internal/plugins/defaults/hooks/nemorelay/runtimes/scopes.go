package runtimes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
)

// session tracks runtime scope state, active turns, and in-flight API calls for a single session.
type session struct {
	// Serializes scope operations for this session.
	mu sync.Mutex
	// Runtime generation in which this session's scope was opened (0 if none).
	generation int
	// Parent session and turn IDs for subagent sessions.
	parent, parentTurn string
	platform, cwd      string
	// Active turns managed by Relay and those with an open scope.
	running map[string]bool
	turns   map[string]bool
	// Open model call scopes mapped to turn IDs, wire-exchanged calls, and request payloads.
	calls     map[string]string
	exchanged map[string]bool
	views     map[string]any
	// Data-use restrictions captured for each request.
	uses map[string][]string
	// Segment turn counter, pending compaction rotation flag, and deferred close flag.
	segmentTurns int
	rotate       bool
	closing      bool
	// Set after scope close so waiting callers retry against a fresh session entry.
	closed bool
}

// sessionOf returns the session entry for id, creating one if missing.
func (h *Host) sessionOf(id string) *session {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	if s == nil {
		s = &session{running: map[string]bool{}, turns: map[string]bool{}, calls: map[string]string{}, exchanged: map[string]bool{},
			views: map[string]any{}, uses: map[string][]string{}}
		h.sessions[id] = s
	}
	return s
}

// held locks and returns an active session entry for id, retrying if it was closed while waiting.
func (h *Host) held(id string) *session {
	for {
		s := h.sessionOf(id)
		s.mu.Lock()
		if !s.closed {
			return s
		}
		s.mu.Unlock()
	}
}

// lookup returns the session entry for id, or nil if none exists.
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

// step sends a bounded scope RPC to the bridge and logs failures once per session.
func (h *Host) step(ctx context.Context, child *bridge.Child, id, method string, params, result any) bool {
	return h.stepped(ctx, child, id, method, params, result) == nil
}

// stepped sends a scope RPC with ScopeTimeout and closes the runtime if it times out.
func (h *Host) stepped(ctx context.Context, child *bridge.Child, id, method string, params, result any) error {
	limit := h.settings().GetDuration(nemorelayconfig.ScopeTimeout)
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	defer cancel()
	err := child.Call(bounded, method, params, result)
	switch {
	case err == nil:
		return nil
	case errors.Is(bounded.Err(), context.DeadlineExceeded):
		h.mu.Lock()
		h.counts.Lost++
		h.mu.Unlock()
		h.once("slow:"+id, fmt.Sprintf("A NeMo Relay step exceeded %v, so its span was dropped and the session will continue: %s.", limit, method))
		// Close the timed-out runtime asynchronously while holding the session lock so pending calls fail immediately and restart.
		go child.Close()
		return context.DeadlineExceeded
	default:
		h.once("step:"+id+":"+method, fmt.Sprintf("NeMo Relay failed to record a step, so the session goes on without it: %s: %v", method, err))
		return err
	}
}

// opened opens the session scope in the current runtime generation, opening any parent session scope first.
func (h *Host) opened(ctx context.Context, child *bridge.Child, id string, s *session) bool {
	generation := h.current()
	if s.generation == generation {
		return true
	}
	if s.parent != "" && s.parent != id {
		// Lock parent after child to preserve consistent lock ordering.
		if parent := h.lookup(s.parent); parent != nil {
			parent.mu.Lock()
			if !parent.closed && parent.generation != generation {
				h.opened(ctx, child, s.parent, parent)
			}
			parent.mu.Unlock()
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
	h.moved()
	return true
}

// managing returns the runtime child and whether the turn has a scope, or nil if unmanaged or skipped.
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
	s := h.held(id)
	defer s.mu.Unlock()
	if !h.opened(ctx, child, id, s) {
		return nil, false
	}
	return child, s.turns[turn]
}

// exchanged marks request as handled over the wire so passive hooks do not duplicate it.
func (h *Host) exchanged(id, request string) {
	if s := h.lookup(id); s != nil && request != "" {
		s.mu.Lock()
		s.exchanged[request] = true
		s.mu.Unlock()
	}
}

// Prompted opens the session scope, rotates segments if configured, and begins the turn scope.
func (r *Runtimes) Prompted(ctx context.Context, cfg *config.Config, e hooks.Prompt) {
	h := r.Of(cfg)
	if h == nil || e.Session == "" || e.Turn == "" {
		return
	}
	s := h.held(e.Session)
	defer s.mu.Unlock()
	if len(s.running) > 0 {
		h.mu.Lock()
		h.skipped[e.Turn] = true
		h.mu.Unlock()
		log.Warn().Str("session", e.Session).Msg("Skipping NeMo Relay for overlapping turn in session")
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

// TurnEnded closes the turn scope, cleans up request tracking, increments segment turns, and runs deferred closes.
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
			delete(s.uses, request)
		}
	}
	s.segmentTurns++
	if s.closing && len(s.running) == 0 {
		h.shut(ctx, e.Session, s, "deferred")
	}
}

// alive returns the running bridge child without starting a new one.
func (h *Host) alive() *bridge.Child {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.child != nil && h.child.Alive() {
		return h.child
	}
	return nil
}

// Requested pushes a primary model call scope before the first attempt.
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
	s.views[e.ID], s.uses[e.ID] = e.Body, slices.Clone(e.DataUse)
	h.begin(ctx, e.Session, s, e.Turn, e.ID, "primary")
}

// begin opens a model call scope under the turn or session if not already open.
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

// Answered records a successful model call and closes its scope.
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

// RequestFailed records a failed model attempt and closes its scope on the final retry.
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

// HelperAsked opens a scope for an auxiliary model call.
func (r *Runtimes) HelperAsked(ctx context.Context, cfg *config.Config, e hooks.AuxRequest) {
	h := r.Of(cfg)
	if h == nil || e.Session == "" || e.ID == "" {
		return
	}
	if h.ready(ctx, cfg.GetDuration(nemorelayconfig.ScopeTimeout)) == nil {
		return
	}
	s := h.held(e.Session)
	defer s.mu.Unlock()
	s.views[e.ID], s.uses[e.ID] = e.Body, slices.Clone(e.DataUse)
	h.begin(ctx, e.Session, s, e.Turn, e.ID, "auxiliary:"+cmp.Or(e.Job, "unknown"))
}

// HelperAnswered records an auxiliary model call result and closes its scope on success.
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

// attempted records a model call attempt via the bridge if not handled over the wire, then closes its scope if final.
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
		// Include request data-use restrictions in the passive record.
		if uses := s.uses[request]; len(uses) > 0 {
			record.Metadata = map[string]any{"data_use": uses}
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
	delete(s.uses, request)
}

// SubagentStarted records parent metadata so the subagent scope opens under its parent on first turn.
func (r *Runtimes) SubagentStarted(ctx context.Context, cfg *config.Config, e hooks.SubagentStarted) {
	h := r.Of(cfg)
	if h == nil || e.ChildSession == nil || e.Parent == nil || *e.ChildSession == *e.Parent {
		return
	}
	s := h.held(*e.ChildSession)
	s.parent, s.parentTurn = *e.Parent, e.ParentTurn
	s.mu.Unlock()
}

// SubagentStopped closes the subagent session scope.
func (r *Runtimes) SubagentStopped(ctx context.Context, cfg *config.Config, e hooks.SubagentStopped) {
	if e.ChildSession != nil {
		r.Closed(ctx, cfg, "subagent_stop", *e.ChildSession)
	}
}

// placed attaches turn placement and schema metadata to a bridge compaction mark.
type placed struct {
	bridge.Mark
	Turn   string            `json:"turn,omitempty"`
	Schema map[string]string `json:"data_schema,omitempty"`
}

// Marked records a compaction mark on the active session or turn scope, stopping for the generation on timeout.
func (r *Runtimes) Marked(ctx context.Context, cfg *config.Config, e hooks.CompactionMark) {
	h := r.Of(cfg)
	if h == nil || e.Session == "" {
		return
	}
	h.mu.Lock()
	child, generation := h.child, h.generation
	stalled := "mark:stalled:" + strconv.Itoa(generation)
	quiet := h.said[stalled]
	h.mu.Unlock()
	if child == nil || !child.Alive() || quiet {
		return
	}
	name := cmp.Or(e.Name, hooks.MarkName(e.Record))
	turn := hooks.TurnOf(ctx)
	mark := placed{Mark: bridge.Mark{Name: name, Data: e.Record, At: epoch(time.Now())},
		Schema: map[string]string{"name": hooks.CompactionSchema, "version": hooks.CompactionVersion}}
	var found bool
	var err error
	if h.follows(turn) {
		found, err = h.mark(ctx, child, generation, e.Session, turn, false, mark)
		if !found && e.Turn != "" && e.Turn != e.Session {
			found, err = h.mark(ctx, child, generation, e.Turn, turn, true, mark)
		}
	}
	switch {
	case !found:
		log.Debug().Str("session", e.Session).Str("mark", name).Msg("No active NeMo Relay scope matches the session compaction mark, so it was skipped")
	case errors.Is(err, context.DeadlineExceeded):
		h.once(stalled, "A NeMo Relay compaction mark exceeded the step timeout, so the remaining marks are skipped until the runtime restarts.")
	}
}

// follows reports whether Relay is tracking turn.
func (h *Host) follows(turn hooks.Turn) bool {
	if turn.ID == "" {
		return true
	}
	h.mu.Lock()
	skipped := h.skipped[turn.ID]
	h.mu.Unlock()
	if skipped {
		return false
	}
	s := h.lookup(turn.Session)
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running[turn.ID] || len(s.running) == 0
}

// mark attaches the compaction mark to the session or turn scope if open in generation.
func (h *Host) mark(ctx context.Context, child *bridge.Child, generation int, id string, turn hooks.Turn, turnOnly bool, mark placed) (bool, error) {
	s := h.lookup(id)
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	live := turn.ID != "" && turn.Session == id && s.running[turn.ID]
	if generation == 0 || s.generation != generation || turnOnly && !live {
		return false, nil
	}
	mark.Session, mark.Turn = id, ""
	if live && s.turns[turn.ID] {
		mark.Turn = turn.ID
	}
	return true, h.stepped(ctx, child, id, bridge.MethodMark, mark, nil)
}

// Compacted schedules segment rotation or closes the superseded session after compaction.
func (r *Runtimes) Compacted(ctx context.Context, cfg *config.Config, e hooks.Compacted) {
	h := r.Of(cfg)
	if h == nil || e.Session == "" || !cfg.GetBool(nemorelayconfig.RotateOnCompaction) {
		return
	}
	if e.Old != "" && e.Old != e.Session {
		r.Closed(ctx, cfg, "compaction", e.Old)
		return
	}
	s := h.held(e.Session)
	s.rotate = true
	s.mu.Unlock()
}

// Closed closes session scopes immediately, or defers closing until active turns finish.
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

// shut closes the session scope in the current runtime and removes the session entry. Caller must hold s.mu.
func (h *Host) shut(ctx context.Context, id string, s *session, reason string) {
	if child := h.alive(); child != nil && s.generation == h.current() && s.generation > 0 {
		h.step(ctx, child, id, bridge.MethodSessionClose, bridge.SessionClose{Session: id, Output: map[string]any{"reason": reason}, At: epoch(time.Now())},
			nil)
	}
	s.closed, s.generation = true, 0
	h.mu.Lock()
	if h.sessions[id] == s {
		delete(h.sessions, id)
	}
	// Prune session-specific deduplicated warnings to prevent unbounded growth.
	for key := range h.said {
		if _, rest, ok := strings.Cut(key, ":"); ok && (rest == id || strings.HasPrefix(rest, id+":")) {
			delete(h.said, key)
		}
	}
	h.mu.Unlock()
	h.moved()
}

// epoch converts t to Unix seconds.
func epoch(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}

// deref returns the string value of text, or empty string if nil.
func deref(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}
