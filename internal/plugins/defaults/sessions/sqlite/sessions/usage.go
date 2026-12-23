package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// usageIdle is how long the usage writer stays idle before exiting; subsequent deltas spawn a new writer.
	usageIdle = 30 * time.Second
	// usageStopWait is the timeout when stopping the usage writer or waiting for an in-flight drain.
	usageStopWait = 10 * time.Second
	// usageLineageMax caps ancestor hops when summing auxiliary task usage.
	usageLineageMax = 100
)

// anonymousSource is the fallback source and surface for sessions created by usage writes before the real surface is known.
const anonymousSource = "unknown"

// recentRoute selects the most recent main-loop attribution row with a known model and provider.
const recentRoute = `SELECT model, billing_provider, billing_base_url, billing_mode, api_call_count FROM session_model_usage
	WHERE session_id = ? AND task = '' AND model <> 'unknown' AND billing_provider <> '' ORDER BY last_seen DESC, rowid DESC LIMIT 1`

// queuedUsage pairs a usage delta with its target session and queue sequence number.
type queuedUsage struct {
	id    string
	delta sessions.UsageDelta
	// seq is the sequence number of the newest merged delta in this item.
	seq uint64
}

// usageQueue buffers main-loop usage deltas and coordinates the single writer goroutine. All fields require mu.
type usageQueue struct {
	mu sync.Mutex
	// waiting holds queued deltas in FIFO order.
	waiting []queuedUsage
	// queued and settled track sequence numbers in queue order; every delta <= settled is complete.
	queued, settled uint64
	// pending holds, for each session with a queued delta that has not settled, the sequence number of its newest queued delta.
	pending map[string]uint64
	// running indicates an active writer goroutine; busy indicates an in-flight batch apply.
	running, busy bool
	// stopping blocks new writers during shutdown; closed forces subsequent deltas to apply inline.
	stopping, closed bool
	// moved broadcasts queue state changes to waiters and is recreated on demand.
	moved chan struct{}
	// cancel cancels the active writer context; done closes when that writer exits.
	cancel context.CancelFunc
	done   chan struct{}
}

// wake notifies all waiters of a queue state change. Caller must hold mu.
func (q *usageQueue) wake() {
	if q.moved != nil {
		close(q.moved)
		q.moved = nil
	}
}

// signal returns a channel closed on the next wake call. Caller must hold mu.
func (q *usageQueue) signal() <-chan struct{} {
	if q.moved == nil {
		q.moved = make(chan struct{})
	}
	return q.moved
}

// take dequeues all waiting items as a batch and marks the queue busy until applyUsageBatch finishes. Caller must hold mu.
func (q *usageQueue) take() []queuedUsage {
	batch := q.waiting
	q.waiting = nil
	q.busy = true
	return batch
}

// giveBack re-queues unapplied items at the front of waiting in original order and clears busy.
func (q *usageQueue) giveBack(rest []queuedUsage) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.waiting = append(slices.Clone(rest), q.waiting...)
	q.busy = false
	q.wake()
}

func (s *store) QueueUsage(ctx context.Context, id string, delta sessions.UsageDelta) error {
	if id == "" {
		return fault.Refuse(fault.ReasonInvalidParams, "session_id", "session_id is required for a usage delta")
	}
	if err := delta.Validate(); err != nil {
		return err
	}
	q := &s.usage
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		// Writer is permanently closed; apply inline and propagate any error.
		if err := s.landUsage(ctx, id, delta); err != nil {
			return err
		}
		s.changed(id)
		return nil
	}
	q.queued++
	q.waiting = append(q.waiting, queuedUsage{id: id, delta: delta, seq: q.queued})
	if q.pending == nil {
		q.pending = map[string]uint64{}
	}
	q.pending[id] = q.queued
	// During stop, stopUsage drains any remaining queued deltas after the writer exits.
	if !q.running && !q.stopping {
		s.startUsageWriter()
	}
	q.wake()
	q.mu.Unlock()
	return nil
}

func (s *store) FlushUsage(ctx context.Context, timeout time.Duration) bool {
	q := &s.usage
	q.mu.Lock()
	target := q.queued
	q.mu.Unlock()
	return s.flushThrough(ctx, target, timeout)
}

// flushUsageOf waits at most timeout until the usage deltas queued for session id so far have landed, and reports whether they have.
// Deltas other sessions queue after id's newest are not waited for, so a read of one session never waits on the model calls other
// sessions make meanwhile, and a session with nothing queued is read at once.
func (s *store) flushUsageOf(ctx context.Context, id string, timeout time.Duration) bool {
	q := &s.usage
	q.mu.Lock()
	target, queued := q.pending[id]
	q.mu.Unlock()
	if !queued {
		return true
	}
	return s.flushThrough(ctx, target, timeout)
}

// flushUsageOfSessions waits at most timeout until the usage deltas queued so far for every session of ids have landed, and reports
// whether they have. A listing that names its sessions waits for their usage alone.
func (s *store) flushUsageOfSessions(ctx context.Context, ids []string, timeout time.Duration) bool {
	q := &s.usage
	q.mu.Lock()
	var target uint64
	for _, id := range ids {
		target = max(target, q.pending[id])
	}
	q.mu.Unlock()
	if target == 0 {
		return true
	}
	return s.flushThrough(ctx, target, timeout)
}

// flushListed waits for the usage a listing with f shows: of the sessions f names, or of every session when f names none.
func (s *store) flushListed(ctx context.Context, f *sessionsv1.Filter) {
	if ids := f.GetIds(); len(ids) > 0 {
		s.flushUsageOfSessions(ctx, ids, sessions.UsageFlushWait)
		return
	}
	s.FlushUsage(ctx, sessions.UsageFlushWait)
}

// flushThrough waits at most timeout until every delta up to the sequence number target has landed, landing the queued deltas itself
// when no writer or other drain runs, and reports whether they have.
func (s *store) flushThrough(ctx context.Context, target uint64, timeout time.Duration) bool {
	q := &s.usage
	q.mu.Lock()
	if q.settled >= target {
		q.mu.Unlock()
		return true
	}
	expiry := time.NewTimer(max(timeout, 0))
	defer expiry.Stop()
	for q.settled < target {
		// Drain directly only when no writer or other drain is active.
		if !q.running && !q.busy && len(q.waiting) > 0 {
			batch := q.take()
			q.mu.Unlock()
			if !s.applyUsageBatch(context.WithoutCancel(ctx), batch) {
				return false
			}
			q.mu.Lock()
			continue
		}
		moved := q.signal()
		q.mu.Unlock()
		select {
		case <-moved:
		case <-expiry.C:
			return s.usageSettled(target)
		case <-ctx.Done():
			return s.usageSettled(target)
		}
		q.mu.Lock()
	}
	q.mu.Unlock()
	return true
}

// usageSettled reports whether all deltas up to target have settled.
func (s *store) usageSettled(target uint64) bool {
	s.usage.mu.Lock()
	defer s.usage.mu.Unlock()
	return s.usage.settled >= target
}

// startUsageWriter launches the background usage writer goroutine. Caller must hold usage.mu.
func (s *store) startUsageWriter() {
	q := &s.usage
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	q.running, q.cancel, q.done = true, cancel, done
	go s.usageWriter(ctx, cancel, done)
}

// usageWriter applies queued usage batches until nextUsage signals exit, finishing any started write even after cancellation.
func (s *store) usageWriter(ctx context.Context, cancel context.CancelFunc, done chan struct{}) {
	defer close(done)
	defer cancel()
	for {
		batch, ok := s.nextUsage(ctx)
		if !ok {
			return
		}
		s.applyUsageBatch(context.WithoutCancel(ctx), batch)
	}
}

// nextUsage waits for waiting items or exits once empty after stop, context cancellation, or usageIdle.
func (s *store) nextUsage(ctx context.Context) ([]queuedUsage, bool) {
	q := &s.usage
	idle := time.NewTimer(usageIdle)
	defer idle.Stop()
	idled := false
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		if len(q.waiting) > 0 && !q.busy {
			return q.take(), true
		}
		if len(q.waiting) == 0 && (q.stopping || idled || ctx.Err() != nil) {
			q.running = false
			q.wake()
			return nil, false
		}
		// Disable expired timers or canceled contexts so select blocks only on remaining channels.
		var ended <-chan struct{}
		if ctx.Err() == nil {
			ended = ctx.Done()
		}
		var expired <-chan time.Time
		if !idled {
			expired = idle.C
		}
		moved := q.signal()
		q.mu.Unlock()
		select {
		case <-moved:
		case <-ended:
		case <-expired:
			idled = true
		}
		q.mu.Lock()
	}
}

// mergeUsage coalesces adjacent compatible deltas for the same session while preserving ordering across sessions and routes.
func mergeUsage(batch []queuedUsage) []queuedUsage {
	var out []queuedUsage
	for _, item := range batch {
		if n := len(out); n > 0 && out[n-1].id == item.id {
			if merged, ok := out[n-1].delta.Merge(item.delta); ok {
				out[n-1].delta, out[n-1].seq = merged, item.seq
				continue
			}
		}
		out = append(out, item)
	}
	return out
}

// applyUsageBatch applies merged deltas in queue order, re-queueing remaining items on errWriterBusy and logging/dropping other write
// failures so usage accounting never blocks turns.
func (s *store) applyUsageBatch(ctx context.Context, batch []queuedUsage) bool {
	q := &s.usage
	var landed []string
	defer func() {
		if len(landed) > 0 {
			s.changed(landed...)
		}
	}()
	merged := mergeUsage(batch)
	// These writes are the usage drain itself: marked, so they do not follow a changed database path, which would wait on this drain.
	ctx = context.WithValue(ctx, usageApplyKey{}, true)
	for i, item := range merged {
		err := s.landUsage(ctx, item.id, item.delta)
		if errors.Is(err, errWriterBusy) {
			q.giveBack(merged[i:])
			log.Debug().Int("deltas", len(merged)-i).Msg("Usage writer connection busy; re-queueing deltas at front of queue")
			return false
		}
		if err != nil {
			log.Warn().Str("session", item.id).Err(err).Msg("Failed to save token usage for model call; session totals exclude this call")
		} else if !slices.Contains(landed, item.id) {
			landed = append(landed, item.id)
		}
		q.mu.Lock()
		q.settled = item.seq
		for session, newest := range q.pending {
			if newest <= q.settled {
				delete(q.pending, session)
			}
		}
		q.wake()
		q.mu.Unlock()
	}
	q.mu.Lock()
	q.busy = false
	q.wake()
	q.mu.Unlock()
	return true
}

// landUsage ensures the target session row exists via guardUsage, then applies the usage delta via applyUsage in idempotent writes.
func (s *store) landUsage(ctx context.Context, id string, delta sessions.UsageDelta) error {
	var model *string
	if route := delta.Route; route != nil && route.HasModel {
		model = &route.Model
	}
	if err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		return s.guardUsage(ctx, tx, id, delta.Source, delta.Profile, model)
	}); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		return applyUsage(ctx, tx, id, delta, false)
	})
}

// guardUsage ensures the target session row exists, fills unset model/source/surface fields from the usage delta, and rejects retired ids.
func (s *store) guardUsage(ctx context.Context, tx *sql.Tx, id, label, profile string, model *string) error {
	source := createdSurface(label)
	var named any
	if model != nil {
		named = *model
	}
	var stored, surface string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(source, ''), surface FROM sessions WHERE id = ?`, id).Scan(&stored, &surface)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		retired, err := retiredIn(ctx, tx, id)
		if err != nil {
			return err
		}
		if retired {
			return &fault.Retired{Session: id}
		}
		made := cmp.Or(source, anonymousSource)
		_, err = tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, created_by, conversation_id, model, started_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, cmp.Or(profile, s.config.Profile()), made, made, s.self(), id, named, now())
		return err
	case err != nil:
		return err
	}
	if model != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET model = ? WHERE id = ? AND model IS NULL`, named, id); err != nil {
			return err
		}
	}
	if source == "" || createdSurface(stored) != "" {
		return nil
	}
	if surface == anonymousSource {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET surface = ? WHERE id = ?`, source, id); err != nil {
			return err
		}
	}
	return stampSource(ctx, tx, id, source)
}

// stopUsage shuts down the usage writer and drains remaining queued deltas (permanently closing the queue when final is true). Caller
// must hold no gate that usage writes acquire.
func (s *store) stopUsage(final bool) {
	q := &s.usage
	q.mu.Lock()
	q.stopping = true
	cancel, done := q.cancel, q.done
	q.wake()
	q.mu.Unlock()
	if done != nil {
		cancel()
		ended := time.NewTimer(usageStopWait)
		select {
		case <-done:
			ended.Stop()
		case <-ended.C:
			s.endStop(final, "Usage writer did not stop in time")
			return
		}
	}
	var drained *time.Timer
	q.mu.Lock()
	for {
		switch {
		case q.busy:
			if drained == nil {
				drained = time.NewTimer(usageStopWait)
				defer drained.Stop()
			}
			moved := q.signal()
			q.mu.Unlock()
			select {
			case <-moved:
			case <-drained.C:
				s.endStop(final, "Concurrent usage queue drain did not finish in time")
				return
			}
			q.mu.Lock()
		case len(q.waiting) == 0:
			// Clear stopping under the same lock check that observed an empty queue.
			q.stopping, q.closed = false, q.closed || final
			q.wake()
			q.mu.Unlock()
			return
		default:
			batch := q.take()
			q.mu.Unlock()
			// Retry batches returned because the writer connection was busy since close waits for that connection next.
			s.applyUsageBatch(context.Background(), batch)
			q.mu.Lock()
		}
	}
}

// endStop ends a timed-out stopUsage call and ensures a writer stays active for any remaining queued deltas.
func (s *store) endStop(final bool, why string) {
	q := &s.usage
	q.mu.Lock()
	left := len(q.waiting)
	q.stopping, q.closed = false, q.closed || final
	if left > 0 && !q.running {
		s.startUsageWriter()
	}
	q.wake()
	q.mu.Unlock()
	log.Warn().Int("queued", left).Dur("waited", usageStopWait).Msg(why + "; remaining queued token usage will be saved after the active write finishes")
}

func (s *store) AuxiliaryUsage(ctx context.Context, id, task string, call sessions.AuxiliaryCall) error {
	if id == "" || task == "" {
		return nil
	}
	if err := call.Validate(); err != nil {
		return err
	}
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		if err := s.guardUsage(ctx, tx, id, "", call.Profile, nil); err != nil {
			return err
		}
		return attributeAuxiliary(ctx, tx, id, task, call)
	})
	if err != nil {
		return err
	}
	s.changed(id)
	return nil
}

func (s *store) SetBillingRoute(ctx context.Context, id, provider, baseURL string, mode *string) error {
	s.flushUsageOf(ctx, id, sessions.UsageFlushWait)
	found := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		found = false
		var one int
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, id).Scan(&one); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		found = true
		return replaceBillingRoute(ctx, tx, id, provider, baseURL, mode)
	})
	if err != nil {
		return err
	}
	if found {
		s.changed(id)
	}
	return nil
}

func (s *store) RecentRoute(ctx context.Context, id string) (*sessions.RouteUsage, error) {
	s.flushUsageOf(ctx, id, sessions.UsageFlushWait)
	var out *sessions.RouteUsage
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		out = nil
		route := sessions.BillingRoute{HasModel: true}
		var calls int64
		err := db.QueryRowContext(ctx, recentRoute, id).Scan(&route.Model, &route.Provider, &route.BaseURL, &route.Mode, &calls)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = &sessions.RouteUsage{Route: route, Calls: calls}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *store) UsageTotals(ctx context.Context, query sessions.UsageTotalsQuery) (sessions.UsageTotals, error) {
	if err := query.Validate(); err != nil {
		return sessions.UsageTotals{}, err
	}
	where, args := `COALESCE(parent_session_id, '') = '' AND message_count >= ?`, []any{query.MinMessages}
	if !query.Archived {
		where += ` AND archived = 0`
	}
	if query.Profile != "" {
		where, args = where+` AND profile = ?`, append(args, query.Profile)
	}
	var out sessions.UsageTotals
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT COALESCE(SUM(input_tokens + output_tokens), 0),
			COALESCE(SUM(COALESCE(actual_cost_usd, estimated_cost_usd, 0)), 0) FROM sessions WHERE `+where, args...).Scan(&out.Tokens, &out.Cost)
	})
	if err != nil {
		return sessions.UsageTotals{}, err
	}
	return out, nil
}

func (s *store) UsageByTask(ctx context.Context, id string) (map[string]sessions.TaskUsage, error) {
	out := map[string]sessions.TaskUsage{}
	if id == "" {
		return out, nil
	}
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			var err error
			out, err = taskUsage(ctx, q, id)
			return err
		})
		if err != nil {
			return nil, err
		}
		if held {
			break
		}
	}
	return out, nil
}

// usageLineage returns id followed by its compression continuation ancestors (up to usageLineageMax), stopping at branches, subagents,
// forks, or roots. Missing sessions return just id.
func usageLineage(ctx context.Context, q querier, id string) ([]string, error) {
	var chain []string
	for current := id; current != "" && len(chain) < usageLineageMax && !slices.Contains(chain, current); {
		chain = append(chain, current)
		var parent, relation string
		err := q.QueryRowContext(ctx, `SELECT COALESCE(parent_session_id, ''), relation FROM sessions WHERE id = ?`, current).Scan(&parent,
			&relation)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		if relation != sessions.RelationContinuation {
			break
		}
		current = parent
	}
	return chain, nil
}

// taskUsage aggregates non-empty task attribution rows across usageLineage(id).
func taskUsage(ctx context.Context, q querier, id string) (map[string]sessions.TaskUsage, error) {
	chain, err := usageLineage(ctx, q, id)
	if err != nil {
		return nil, err
	}
	listed, err := json.Marshal(chain)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT task, COALESCE(SUM(api_call_count), 0), COALESCE(SUM(input_tokens), 0),
		COALESCE(SUM(output_tokens), 0), COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_write_tokens), 0),
		COALESCE(SUM(reasoning_tokens), 0), COALESCE(SUM(estimated_cost_usd), 0), COALESCE(SUM(actual_cost_usd), 0) FROM session_model_usage
		WHERE session_id IN (SELECT value FROM json_each(?)) AND task <> '' GROUP BY task`, string(listed))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]sessions.TaskUsage{}
	for rows.Next() {
		var used sessions.TaskUsage
		t := &used.Tokens
		if err := rows.Scan(&used.Task, &used.Calls, &t.Input, &t.Output, &t.CacheRead, &t.CacheWrite, &t.Reasoning, &used.Estimated,
			&used.Actual); err != nil {
			return nil, err
		}
		out[used.Task] = used
	}
	return out, rows.Err()
}

func (s *store) CacheClock(ctx context.Context, id string) (*sessions.CacheClock, error) {
	s.flushUsageOf(ctx, id, sessions.UsageFlushWait)
	var out *sessions.CacheClock
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		out = nil
		var text sql.NullString
		var last sql.NullFloat64
		var generation int64
		// Fall back to the latest active assistant message timestamp only if the session read or wrote prompt cache tokens.
		err := db.QueryRowContext(ctx, `SELECT s.prompt_cache_clock, CASE WHEN s.cache_read_tokens + s.cache_write_tokens > 0 THEN
			(SELECT MAX(m.timestamp) FROM messages m WHERE m.session_id = s.id AND m.role = 'assistant' AND m.active = 1) END, (`+archivedRows+`)
			FROM sessions s WHERE s.id = ?`, id, id).Scan(&text, &last, &generation)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = &sessions.CacheClock{Text: text.String, Generation: generation}
		if last.Valid {
			out.LastAssistant = fromSeconds(last.Float64)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *store) CacheGeneration(ctx context.Context, id string) (int64, error) {
	var generation int64
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, archivedRows, id).Scan(&generation)
	})
	if err != nil {
		return 0, err
	}
	return generation, nil
}
