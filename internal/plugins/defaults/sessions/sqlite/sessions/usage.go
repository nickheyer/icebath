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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

const (
	// How long the usage writer waits for a delta before it ends. The next delta queued starts another
	usageIdle = 30 * time.Second
	// How long a stop of the usage writer waits for the writer to end, and then for a drain another caller took up
	usageStopWait = 10 * time.Second
	// The most sessions a sum of helper usage walks up from the session it reads
	usageLineageMax = 100
)

// anonymousSource is the source and surface of a session row a usage write made before the surface that made the session was known
const anonymousSource = "unknown"

// recentRoute reads the newest main loop attribution row of a session that names a model and a provider: the newest last use first and,
// on a tie, the row made later
const recentRoute = `SELECT model, billing_provider, billing_base_url, billing_mode, api_call_count FROM session_model_usage
	WHERE session_id = ? AND task = '' AND model <> 'unknown' AND billing_provider <> '' ORDER BY last_seen DESC, rowid DESC LIMIT 1`

// queuedUsage is one delta waiting for the usage writer, with the session it bills
type queuedUsage struct {
	id    string
	delta sessions.UsageDelta
	// seq is the queue number of the newest delta it holds. A merge of adjacent deltas takes the number of the last one it merged
	seq uint64
}

// usageQueue is the store's queue of main loop usage deltas and the state of the one writer goroutine that applies them. Its zero value is
// an empty queue with no writer. Every field is read and written with mu held
type usageQueue struct {
	mu sync.Mutex
	// waiting holds the deltas no one took yet, oldest first
	waiting []queuedUsage
	// queued is the number of the newest delta queued, and settled the number of the newest delta applied or dropped. Deltas settle in
	// queue order, so every delta numbered up to settled is done with
	queued, settled uint64
	// running is set while a writer goroutine lives. busy is set while a batch taken off the queue is being applied, by the writer or by a
	// caller that drains the queue itself, and no one else takes a batch meanwhile
	running, busy bool
	// stopping is set while a stop waits out the writer and applies what is left, and no writer starts meanwhile. closed is set once the
	// store's close stopped the writer for good, after which a delta applies at once
	stopping, closed bool
	// moved is closed when the state above changes, which wakes every waiter, and the next waiter makes it again
	moved chan struct{}
	// cancel ends the context of the newest writer, and done is closed when that writer returns
	cancel context.CancelFunc
	done   chan struct{}
}

// wake tells every waiter that the queue changed. The caller holds mu
func (q *usageQueue) wake() {
	if q.moved != nil {
		close(q.moved)
		q.moved = nil
	}
}

// signal returns the channel the next wake closes. The caller holds mu
func (q *usageQueue) signal() <-chan struct{} {
	if q.moved == nil {
		q.moved = make(chan struct{})
	}
	return q.moved
}

// take moves every waiting delta into a batch for the caller to apply and marks the queue busy until applyUsageBatch is done with it. The
// caller holds mu
func (q *usageQueue) take() []queuedUsage {
	batch := q.waiting
	q.waiting = nil
	q.busy = true
	return batch
}

// giveBack puts the deltas of a batch that could not be applied back at the front of the queue, in their order and ahead of every delta
// queued since, and frees the queue for the next batch. It takes mu itself
func (q *usageQueue) giveBack(rest []queuedUsage) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.waiting = append(slices.Clone(rest), q.waiting...)
	q.busy = false
	q.wake()
}

func (s *store) QueueUsage(ctx context.Context, id string, delta sessions.UsageDelta) error {
	if id == "" {
		return fault.Refuse(fault.ReasonInvalidParams, "session_id", "a usage delta names the session it bills")
	}
	if err := delta.Validate(); err != nil {
		return err
	}
	q := &s.usage
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		// The close stopped the writer for good, so the delta lands now and its failure goes back to the caller
		if err := s.landUsage(ctx, id, delta); err != nil {
			return err
		}
		s.changed(id)
		return nil
	}
	q.queued++
	q.waiting = append(q.waiting, queuedUsage{id: id, delta: delta, seq: q.queued})
	// While a stop runs, the stop applies what is queued once the writer is gone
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
	if q.settled >= target {
		q.mu.Unlock()
		return true
	}
	expiry := time.NewTimer(max(timeout, 0))
	defer expiry.Stop()
	for q.settled < target {
		// A live writer is the only one to apply deltas, so the order holds. With none, the caller applies what waits, however long it takes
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

// usageSettled reports whether every delta numbered up to target is applied or dropped
func (s *store) usageSettled(target uint64) bool {
	s.usage.mu.Lock()
	defer s.usage.mu.Unlock()
	return s.usage.settled >= target
}

// startUsageWriter starts the writer goroutine of the usage queue. Its context ends at a stop of the writer, and the writer also ends once
// it finds the queue empty after usageIdle. The caller holds the queue's mu
func (s *store) startUsageWriter() {
	q := &s.usage
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	q.running, q.cancel, q.done = true, cancel, done
	go s.usageWriter(ctx, cancel, done)
}

// usageWriter applies the batches of the usage queue one after another until nextUsage tells it to end. A write it began always finishes,
// also when its context ends meanwhile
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

// nextUsage waits for the writer's next batch and takes it off the queue. It reports false when the writer is to end, which it only is
// with the queue empty: a stop asked for the end, the writer's context ended, or usageIdle passed with nothing queued. The writer is marked
// gone in the same hold of mu, so a delta queued after that starts a new writer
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
		// An ended context or a spent timer would wake the wait again at once, so the wait then listens to the queue alone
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

// mergeUsage returns the batch with each run of adjacent deltas of one session merged where sessions.UsageDelta.Merge merges them, which
// applies the same as the deltas one after the other. Order across sessions and routes stays as queued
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

// applyUsageBatch applies a batch taken off the queue in queue order, merged by mergeUsage, each delta in writes of its own (landUsage).
// A delta whose write fails is logged and dropped, so accounting never fails a turn. A delta whose write could not begin because another
// write of this process held the writer connection past the patience goes back to the front of the queue with every delta after it, in
// order, and applyUsageBatch reports false. Each delta settles as soon as it is done with, the queue is free for the next batch at the end,
// and the watchers hear once of the sessions whose usage landed
func (s *store) applyUsageBatch(ctx context.Context, batch []queuedUsage) bool {
	q := &s.usage
	var landed []string
	defer func() {
		if len(landed) > 0 {
			s.changed(landed...)
		}
	}()
	merged := mergeUsage(batch)
	for i, item := range merged {
		err := s.landUsage(ctx, item.id, item.delta)
		if errors.Is(err, errWriterBusy) {
			q.giveBack(merged[i:])
			log.Debug().Int("deltas", len(merged)-i).Msg("The usage writer found the writer connection of this process busy past its patience, " +
				"so its usage deltas wait at the front of the queue for the next try")
			return false
		}
		if err != nil {
			log.Warn().Str("session", item.id).Err(err).Msg("The token usage of a model call could not be saved, so the session's totals " +
				"leave it out")
		} else if !slices.Contains(landed, item.id) {
			landed = append(landed, item.id)
		}
		q.mu.Lock()
		q.settled = item.seq
		q.wake()
		q.mu.Unlock()
	}
	q.mu.Lock()
	q.busy = false
	q.wake()
	q.mu.Unlock()
	return true
}

// landUsage applies one main loop delta in two writes, in the order the usage contract gives: first the row guard (guardUsage) with the
// delta's source, profile and model in a write of its own, which waits as long as a transcript write, so the row it makes or fills stays
// when the accounting fails; then the accounting (applyUsage) in a write of the usual patience. Both are safe to run again, so a delta
// given back after either write applies the same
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

// guardUsage makes sure the session a usage write bills has its row, inside the caller's write. A session without a row gets one under
// profile, the profile of the settings when it is empty, with the source createdSurface takes from label, or anonymousSource when the label
// names none, and with model when it is not nil. A session id a delete retired is never made again: it is refused with *fault.Retired. A
// row without a model takes model when it is not nil, whether or not the write accounts usage, so a route that names an empty model leaves
// empty text there. A row whose source is still unset (unsetSource) takes the label's source, and its compression ancestors with it
// (stampSource), and a surface a usage write left anonymous takes the source too. A row with a source of its own keeps it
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

// stopUsage stops the usage writer: it asks the writer to end once the queue is empty, waits for it up to usageStopWait, waits up to as long
// again for a drain another caller took up, and then applies on the caller what is left, deltas queued meanwhile included, until the queue
// is empty. With final the stop is for good and every later delta applies at once. Otherwise the next delta starts a new writer, as after
// LetGo, whose next use opens the file then at the path. A stop that gives up waiting ends at once and leaves the deltas to the write in
// progress (endStop), which the log says. The caller holds no gate, which the writes of the writer and of the drain take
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
			s.endStop(final, "The usage writer did not stop in time")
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
				s.endStop(final, "Another drain of the usage queue did not finish in time")
				return
			}
			q.mu.Lock()
		case len(q.waiting) == 0:
			// The stop ends in the same hold of mu that found the queue empty, so no delta waits behind it with no one to apply it
			q.stopping, q.closed = false, q.closed || final
			q.wake()
			q.mu.Unlock()
			return
		default:
			batch := q.take()
			q.mu.Unlock()
			// A batch the busy writer connection sent back is tried again, since the close waits for that connection next anyway
			s.applyUsageBatch(context.Background(), batch)
			q.mu.Lock()
		}
	}
}

// endStop ends a stop that gave up waiting, for good with final, and logs why with how many deltas wait. Deltas that wait with no writer
// alive get a new one, which applies them once the drain in progress is done, so none is left behind with no one to apply it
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
	log.Warn().Int("queued", left).Dur("waited", usageStopWait).Msg(why + ", so the token usage still queued is saved once the write in " +
		"progress ends")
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
	s.FlushUsage(ctx, sessions.UsageFlushWait)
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
	s.FlushUsage(ctx, sessions.UsageFlushWait)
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

// usageLineage returns the sessions whose helper usage counts for the session, the session first: the session and the sessions it
// continues by parent, up to the first session of its conversation, which counts. A branch, a subagent, a fork and a spawned session start
// a conversation of their own and own their spend, so the walk stops at them as it stops at a session without a parent. The walk takes at
// most usageLineageMax sessions and never one twice, and a session the store does not have stands alone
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

// taskUsage sums the attribution rows with a task, per task, over the sessions of usageLineage. Main loop rows never count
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
	s.FlushUsage(ctx, sessions.UsageFlushWait)
	var out *sessions.CacheClock
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		out = nil
		var text sql.NullString
		var last sql.NullFloat64
		var generation int64
		// The newest active assistant message stands in for a clock only while the session read or wrote the provider's prompt cache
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
