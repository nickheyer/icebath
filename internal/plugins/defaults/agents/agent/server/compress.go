package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Grace period for a timed-out compression before abandoning it.
	cancelGrace = 5 * time.Second
	// Maximum wait for persisting a compression activity status update.
	stampWait = 10 * time.Second
	// Maximum concurrent compressions allowed across all sessions.
	compressionSlots = 4
	// Default and maximum trailing user exchanges preserved during manual compression.
	keepLast    = 2
	maxKeepLast = 100
)

// agentClock provides time operations for compression watchdogs and lock leases.
type agentClock interface {
	Now() time.Time
	// NewTimer fires after duration d. Calling stop cancels the timer and reports whether it was still pending.
	NewTimer(d time.Duration) (fire <-chan time.Time, stop func() bool)
	// WithTimeout returns a context bounded by duration d on this clock.
	WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
}

// realClock implements agentClock using the system clock.
type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) NewTimer(d time.Duration) (<-chan time.Time, func() bool) {
	timer := time.NewTimer(d)
	return timer.C, timer.Stop
}

func (realClock) WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}

// timing returns the agent's clock, defaulting to realClock.
func (a *Agent) timing() agentClock {
	if a.clock == nil {
		return realClock{}
	}
	return a.clock
}

// compressing describes parameters for a single context compression request.
type compressing struct {
	// Source trigger: preflight, pre_api, post_tool, idle, overflow, engine_preflight, manual, or cleanup.
	trigger string
	// Last measured token count of the request.
	tokens int
	focus  string
	// User-requested compression that bypasses trigger thresholds, backoffs, and guards.
	force bool
	// Skips the failure cooldown check.
	bypass     bool
	aggressive bool
	// Trailing exchanges excluded from compression (0 compresses the entire session).
	keep int
	// Side-channel compression (such as pre-reply cleanup): runs once with custom limits on a dedicated engine,
	// stores in place, and lets the caller handle failures.
	beside        bool
	idle, ceiling time.Duration
	// The caller tells the person itself when the configured summary model failed and another made the summary (gateway.Tidied.Helper),
	// so the session is not told a second time.
	reported bool
	// Provider refusal reason that triggered this compression, if any.
	overflow string
}

// compressed describes a compression attempt outcome.
type compressed struct {
	// Whether session messages were updated, and whether a continuation session was created.
	stored  bool
	rotated bool
	// Non-storage reason: blocked, lock, saturated, rotated, aborted, unchanged, empty, refused, stale, failed, or timeout.
	reason string
	// True when a side-channel compression exceeded its total duration limit rather than stalling.
	overran bool
	// Model messages before and after compression (identical if nothing was stored).
	before, after []*sessionsv1.Message
	result        *contexts.Result
}

// compress runs context compression under the session's compression lock and watchdog, committing in place or to a continuation session.
func (a *Agent) compress(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, ask compressing) (
	out compressed, err error) {
	// Emits a telemetry record for every compression attempt, even on early errors.
	att := a.beginAttempt(env, engine, ask)
	parent, clock := ctx, a.timing()
	defer func() { a.logRaised(parent, r, settings, att, parent, err, "aborted") }()
	store, err := a.store()
	if err != nil {
		return compressed{}, err
	}
	out = compressed{reason: "blocked"}
	r.mu.Lock()
	r.cx.deferred, r.cx.timedOut = "", false
	r.mu.Unlock()
	hold := &summaryHold{a: a}
	select {
	case a.slots <- struct{}{}:
		hold.slot = true
		defer hold.release()
	default:
		log.Warn().Msgf("Context compression pool saturated (%d workers busy), refusing new compression this cycle and continuing "+
			"without compression. Wedged workers are fence-cancelled and free their slot when they return. If this persists, check the "+
			"summary provider health.", compressionSlots)
		a.logBypassed(parent, r, settings, att, "aborted", "aborted", "pool_saturated")
		out.reason = "saturated"
		return out, nil
	}
	// Route compression lock, reopen, and metadata operations through the run's receipt stream when active.
	summary := summaryOf(store, r)
	// Reopens an orphaned compression-ended session before acquiring the lock, because any active lock keeps it closed.
	closed, other, err := a.orphaned(ctx, summary, env.Session)
	if err != nil {
		return out, err
	}
	if closed {
		a.lockSkipped(r, env.Session, other, ask)
		a.logAttempt(parent, r, settings, att, attemptEnd{status: "aborted", split: "aborted", failure: "lock_contended", holder: other})
		out.reason = "lock"
		return out, nil
	}
	// Acquires the cross-process compression lock for this session, or defers if another process owns it.
	lock, other, err := a.compressionOf(ctx, summary, env.Session)
	if err != nil {
		return out, err
	}
	if lock == nil {
		a.lockSkipped(r, env.Session, other, ask)
		a.logAttempt(parent, r, settings, att, attemptEnd{status: "aborted", split: "aborted", failure: "lock_contended", holder: other})
		out.reason = "lock"
		return out, nil
	}
	hold.take(lock)
	// Run under the lock context so lock renewal failures or store replacement cancel the compression.
	defer func() {
		if err != nil {
			err = lock.failure(parent, err)
		}
	}()
	ctx = lock.ctx
	// Adopt any live continuation session created before acquiring the lock, and abort if lineage is unreadable.
	tip, err := summary.Tip(ctx, env.Session)
	if err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		log.Warn().Err(err).Msgf("Compression session ownership lookup failed for session=%s - skipping compression this cycle", env.Session)
		a.logBypassed(parent, r, settings, att, "aborted", "not_applicable", "session_ownership_unreadable")
		out.reason = "aborted"
		return out, nil
	}
	if tip != "" && tip != env.Session {
		// Side-channel compressions do not rotate the active run.
		if ask.beside {
			a.logBypassed(parent, r, settings, att, "skipped", "not_applicable", "session_ownership_lost")
			out.reason = "rotated"
			return out, nil
		}
		adopted, err := liveTip(ctx, summary, env.Session, tip)
		if err != nil {
			return out, err
		}
		if !adopted {
			log.Warn().Msgf("Compression skipped: session=%s was already rotated by another compression path, but no live continuation "+
				"could be adopted", env.Session)
			a.logBypassed(parent, r, settings, att, "skipped", "not_applicable", "session_ownership_lost")
			out.reason = "rotated"
			return out, nil
		}
		if err := a.moveOnto(ctx, r, tip); err != nil {
			return out, err
		}
		log.Warn().Msgf("Compression recovery: stale session=%s adopted live continuation=%s", env.Session, tip)
		a.logBypassed(parent, r, settings, att, "skipped", "not_applicable", "session_ownership_lost")
		out.stored, out.rotated, out.reason = true, true, "rotated"
		return out, nil
	}
	if !ask.force && ask.trigger != "engine_preflight" && !ask.beside {
		if due, why := engine.Due(ctx, ask.tokens); !due {
			if strings.HasPrefix(why, "cooldown") || strings.HasPrefix(why, "structural_backoff") {
				status := engine.Status()
				r.mu.Lock()
				r.cx.deferred = "transient:" + why
				r.mu.Unlock()
				log.Info().Msgf("Skipping automatic compression re-entry: transient guard active (%s, session=%s, last failure: %s). "+
					"Retrying after backoff lapses, or use /compress to retry immediately", why, env.Session,
					cmp.Or(status.Blocked, "unknown"))
			}
			// Record gated skips with a reason. Sessions below threshold do not log an attempt.
			if why != "" {
				a.logBypassed(parent, r, settings, att, "blocked", "not_applicable", blockedClass(why))
			} else {
				att.logged = true
			}
			return out, nil
		}
	}
	// Capture transcript revision before reading messages to detect concurrent in-place edits.
	_, _, revision, err := store.TranscriptMark(ctx, env.Session)
	if err != nil {
		return out, err
	}
	history, err := store.Messages(ctx, env.Session, sessions.Model)
	if err != nil {
		return out, err
	}
	out.before, out.after = history, history
	if len(history) == 0 {
		a.logAttempt(parent, r, settings, att, attemptEnd{status: "aborted", split: "aborted", failure: "insufficient_messages"})
		out.reason = "unchanged"
		return out, nil
	}
	head, kept := history, []*sessionsv1.Message(nil)
	if ask.keep > 0 {
		head, kept = splitKeep(history, ask.keep)
	}
	// Checkpoint evicted messages with the profile memory service before summarizing, and abort if a required checkpoint fails.
	remember := &remembering{Engine: engine, ask: func(ctx context.Context) (string, error) {
		return a.contexts.Remembered(ctx, settings, env.Session, head, settings.GetBool(contextsconfig.CheckpointRequired))
	}}
	var restore func()
	if snapshotter, ok := engine.(contexts.Snapshotter); ok {
		restore = snapshotter.Snapshot()
	}
	if text := engine.Announce(ask.trigger, compactionStatus); text != "" {
		a.activity(r, settings, text, true)
	}
	r.mu.Lock()
	r.cx.running = true
	r.mu.Unlock()
	// Marks the session as actively compressing and refreshes the stamp on progress.
	a.stamp(store, r, compactionStatus, sessions.ProvenanceCompression)
	beating := *env
	beating.Progress = func() {
		if env.Progress != nil {
			env.Progress()
		}
		a.stamp(store, r, compactionStatus, sessions.ProvenanceCompression)
	}
	defer func() {
		a.unstamp(store, r)
		r.mu.Lock()
		r.cx.running = false
		r.mu.Unlock()
		// Keeps the completion activity line visible when compression succeeded.
		if !out.stored {
			a.settle(r, settings)
		}
	}()
	r.rearm()
	request := &contexts.Request{Messages: head, Tokens: ask.tokens, Focus: ask.focus, Force: ask.force, Bypass: ask.bypass, Aggressive: ask.aggressive}
	var result *contexts.Result
	if ask.beside {
		var deadline atomic.Int64
		deadline.Store(clock.Now().Add(ask.ceiling).UnixNano())
		ran := a.attempt(ctx, &beating, remember, request, ask.idle, &deadline, hold)
		result, out.overran, err = ran.result, ran.total, ran.err
	} else {
		result, err = a.watched(ctx, r, settings, &beating, remember, request, restore, att, hold)
	}
	if err != nil {
		if restore != nil {
			restore()
		}
		return out, err
	}
	if result == nil {
		if ask.beside {
			if restore != nil {
				restore()
			}
			// Record that pre-reply cleanup timed out while holding the turn.
			a.stamp(store, r, "Pre-reply compression timed out.", sessions.ProvenanceCompressionTurnhold)
			a.logAttempt(parent, r, settings, att, attemptEnd{status: "aborted", split: "aborted", failure: "commit_fence_cancelled"})
		}
		// The watchdog already logged each timed-out attempt.
		att.logged = true
		out.reason = "timeout"
		return out, nil
	}
	out.result = result
	list := result.Messages
	if reason := a.rejected(r, engine, head, result, ask.beside); reason != "" {
		failure := ""
		switch {
		case reason == "unchanged":
			failure = "no_progress"
		case reason == "empty":
			failure = "empty_transcript"
		case strings.TrimSpace(result.Failure) != "":
			failure = "summary_generation_aborted"
		}
		a.logAttempt(parent, r, settings, att, attemptEnd{status: "aborted", split: "aborted", failure: failure, result: result})
		out.reason = reason
		return out, nil
	}
	if !ask.reported || result.Failure != "" || result.AuxModel == "" {
		a.fellBack(r, result)
	}
	if len(kept) > 0 {
		list = rejoin(list, kept)
	}
	p := r.pricing()
	list = keepReply(p, history, list, env.Session)
	list, heads := a.carry(parent, env, list)
	list = withUserTurn(history, list)
	if original, candidate := p.estimate(history), p.estimate(list); candidate > original {
		if salvaged := salvage(p, engine, history, list, heads, original); salvaged != nil {
			log.Info().Msgf("Compression salvage recovered a shrinking transcript (session=%s, ~%s -> ~%s tokens)", env.Session,
				strs.Thousands(original), strs.Thousands(p.estimate(salvaged)))
			list = salvaged
		}
	}
	if grown := p.estimate(list) > p.estimate(history); grown {
		log.Warn().Msgf("Compression refused: compressed transcript would be larger than the original (session=%s, ~%s -> ~%s tokens), "+
			"keeping the original transcript unchanged", env.Session, strs.Thousands(p.estimate(history)),
			strs.Thousands(p.estimate(list)))
		if !ask.beside {
			a.tell(r, "Skipped summarizing because the summary was longer than the messages it would replace. No messages were lost.")
		}
		engine.Settled(contexts.Outcome{Refused: true})
		a.logAttempt(parent, r, settings, att, attemptEnd{status: "aborted", split: "aborted", failure: "would_grow", result: result})
		out.reason = "refused"
		return out, nil
	}
	// Renews the lock right before committing so stale lock holders cannot overwrite newer summaries.
	committing := clock.Now()
	inPlace := ask.beside || settings.GetBool(contextsconfig.InPlace)
	rotated, err := "", lock.renew(ctx)
	if err == nil {
		rotated, err = a.commit(ctx, r, store, env, history, list, revision, lock, inPlace)
	}
	if err != nil {
		// Treats a created continuation as stored even if post-commit steps failed. In-place writes are atomic.
		rewritten := !inPlace && rotated != ""
		spent := clock.Now().Sub(committing)
		end := attemptEnd{status: "aborted", split: "aborted", result: result, rewritten: &rewritten, commit: &spent}
		if inPlace || rewritten {
			end.split = "failed_not_indexed"
		}
		if rewritten {
			end.before, end.after = history, list
		}
		if ctx.Err() != nil {
			// Restore engine state on cancellation unless a continuation was already committed.
			switch {
			case rewritten:
				engine.Settled(contexts.Outcome{Failure: ctx.Err().Error()})
			case restore != nil:
				restore()
			}
			end.failure = raisedClass(parent, ctx.Err())
			a.logAttempt(parent, r, settings, att, end)
			return out, ctx.Err()
		}
		// Discard stale summaries when the session changed concurrently. Stream errors indicate store failures.
		_, stopped := errors.AsType[*workers.Stopped](err)
		if !stopped && (errors.Is(err, fault.ErrHeldRowRewritten) || errors.Is(err, fault.ErrCompressionPublishRefused)) {
			log.Info().Err(err).Msgf("Compression discarded: the session changed while it was summarized (session=%s)", env.Session)
			engine.Settled(contexts.Outcome{Failure: err.Error(), Stale: true})
			end.failure = "snapshot_stale"
			a.logAttempt(parent, r, settings, att, end)
			out.reason = "stale"
			return out, nil
		}
		log.Warn().Msgf("Session DB compression split failed, new session will NOT be indexed: %s", err)
		engine.Settled(contexts.Outcome{Failure: err.Error()})
		end.failure = "session_split_failed"
		a.logAttempt(parent, r, settings, att, end)
		out.reason = "failed"
		return out, nil
	}
	// Post-commit updates run under the parent context regardless of lock state.
	ctx = parent
	left := p.sized(list)
	engine.Settled(contexts.Outcome{Stored: true, Size: left})
	// Release memory held by the replaced context messages.
	if a.contexts != nil {
		a.contexts.Trim(settings, contexts.Trimming{Reason: contexts.TrimSummary})
	}
	previous := env.Session
	next := previous
	if rotated != "" {
		next = rotated
	}
	engine.Compressed(previous, next)
	a.compacted(ctx, r, settings, store, next)
	out.stored, out.rotated, out.reason, out.after = true, rotated != "", "", list
	split, rewritten, spent := "in_place_committed", true, clock.Now().Sub(committing)
	if rotated != "" {
		split = "rotated_committed"
	}
	a.logAttempt(ctx, r, settings, att, attemptEnd{status: "committed", split: split, result: result, before: history, after: list,
		rewritten: &rewritten, commit: &spent})
	count := engine.Status().Compressions
	log.Info().Msgf("context compression done: session=%s messages=%d->%d rough_tokens=~%s awaiting_real_usage=true", next, len(history),
		len(list), strs.Thousands(left.Tokens))
	if count >= 2 {
		a.tell(r, fmt.Sprintf("⚠ This session has been summarized %s, so the agent may remember early details less well. Consider /new to "+
			"start a new session.", strs.Count(count, "time")))
	}
	return out, nil
}

// stamp writes the compression activity status to the store, throttled to sessions.ActivityHeartbeat except for terminal states.
func (a *Agent) stamp(store sessions.Store, r *run, text, provenance string) {
	clock := a.timing()
	r.mu.Lock()
	due := sessions.TerminalCompression(provenance) || clock.Now().Sub(r.stamped) >= sessions.ActivityHeartbeat
	if due {
		r.stamped = clock.Now()
	}
	r.mu.Unlock()
	if !due {
		return
	}
	ctx, cancel := clock.WithTimeout(context.WithoutCancel(a.ctx), stampWait)
	defer cancel()
	id := r.sessionID()
	var err error
	// Route activity stamps through the active receipt stream to keep them fenced with turn writes.
	if stream := r.writesThroughOn(id); stream != nil {
		err = summaryWrite(ctx, store, stream, func() error {
			return workers.TouchActivity(ctx, stream, workers.Activity{Description: &text, Provenance: &provenance})
		})
	} else {
		err = store.Touch(ctx, id, time.Time{}, text, provenance)
	}
	if err != nil {
		log.Debug().Err(err).Str("session", id).Msg("Failed to store session activity stamp")
	}
}

// unstamp clears the active compression heartbeat stamp while preserving timeout or turn-hold stamps.
func (a *Agent) unstamp(store sessions.Store, r *run) {
	ctx, cancel := a.timing().WithTimeout(context.WithoutCancel(a.ctx), stampWait)
	defer cancel()
	id := r.sessionID()
	session, err := store.Get(ctx, id)
	if err == nil && session.GetLastActivityProvenance() == sessions.ProvenanceCompression {
		if stream := r.writesThroughOn(id); stream != nil {
			err = summaryWrite(ctx, store, stream, func() error {
				return workers.ClearActivity(ctx, stream)
			})
		} else {
			err = store.ClearActivity(ctx, id)
		}
	}
	if err != nil {
		log.Debug().Err(err).Str("session", id).Msg("Failed to clear summary activity stamp")
	}
}

// orphaned reopens an orphaned compression-ended session if possible, or reports it closed along with the active lock holder.
func (a *Agent) orphaned(ctx context.Context, store sessions.Store, session string) (bool, string, error) {
	record, err := store.Get(ctx, session)
	if err != nil {
		return false, "", err
	}
	if record.GetEndReason() != sessions.EndCompression {
		return false, "", nil
	}
	tip, err := store.Tip(ctx, session)
	if err != nil || tip != session {
		return false, "", err
	}
	reopened, err := store.ReopenOrphan(ctx, session)
	if err != nil {
		return false, "", err
	}
	if reopened {
		log.Warn().Msgf("Compression recovery: reopened orphaned session %s with no continuation", session)
		return false, "", nil
	}
	other, err := store.Coordination().CompressionLockHolder(ctx, session)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("Failed to read compression lock holder for session")
	}
	return true, other, nil
}

// liveTip reports whether tip is a live, non-empty continuation session that the run can adopt.
func liveTip(ctx context.Context, store sessions.Store, session, tip string) (bool, error) {
	record, err := store.Get(ctx, tip)
	if errors.Is(err, sessions.ErrNotFound) {
		return false, nil
	}
	if err != nil || record.GetEnded() != nil {
		return false, err
	}
	held, err := store.Messages(ctx, tip, sessions.Model)
	if err != nil || len(held) == 0 {
		return false, err
	}
	again, err := store.Tip(ctx, session)
	return err == nil && again == tip, err
}

// summaryOf wraps store in a summaryStore when both store and r are non-nil.
func summaryOf(store sessions.Store, r *run) sessions.Store {
	if store == nil || r == nil {
		return store
	}
	return summaryStore{Store: store, r: r}
}

// summaryStore routes compression state reads and writes through the run's active receipt stream so they remain fenced with turn writes.
type summaryStore struct {
	sessions.Store
	r *run
}

func (s summaryStore) Coordination() authority.Coordination {
	return summaryCoordination{Coordination: s.Store.Coordination(), store: s.Store, r: s.r}
}

// summaryWrite executes a void stream write via receipted, retrying if epoch migration occurs.
func summaryWrite(ctx context.Context, store sessions.Store, stream *workers.Stream, write func() error) error {
	_, _, err := receipted(ctx, store, stream, func() (struct{}, error) {
		return struct{}{}, write()
	})
	return err
}

// summaryAnswer executes a stream operation via receipted, using again to read the result if a response is lost during epoch migration.
func summaryAnswer[T any](ctx context.Context, store sessions.Store, stream *workers.Stream, operation, again func() (T, error)) (T, error) {
	for {
		out, blind, err := receipted(ctx, store, stream, operation)
		if err != nil || !blind {
			return out, err
		}
		operation = again
	}
}

func (s summaryStore) Get(ctx context.Context, id string) (*sessionsv1.Session, error) {
	stream := s.r.writesThroughOn(id)
	if stream == nil {
		return s.Store.Get(ctx, id)
	}
	read := func() (workers.SessionContext, error) {
		return workers.CompressionContext(ctx, stream, id)
	}
	got, err := summaryAnswer(ctx, s.Store, stream, read, read)
	if err != nil {
		return nil, err
	}
	return got.Session, nil
}

func (s summaryStore) Tip(ctx context.Context, id string) (string, error) {
	stream := s.r.writesThroughOn(id)
	if stream == nil {
		return s.Store.Tip(ctx, id)
	}
	read := func() (workers.LineageView, error) {
		return workers.CompressionLineage(ctx, stream, id)
	}
	view, err := summaryAnswer(ctx, s.Store, stream, read, read)
	if err != nil {
		return "", err
	}
	return view.Tip, nil
}

func (s summaryStore) ReopenOrphan(ctx context.Context, id string) (bool, error) {
	stream := s.r.writesThroughOn(id)
	if stream == nil {
		return s.Store.ReopenOrphan(ctx, id)
	}
	// If the reopen response was lost, check whether the session is currently open.
	return summaryAnswer(ctx, s.Store, stream, func() (bool, error) {
		return workers.ReopenOrphanedCompression(ctx, stream)
	}, func() (bool, error) {
		read, err := workers.CompressionContext(ctx, stream, id)
		return err == nil && read.Session.GetEnded() == nil, err
	})
}

func (s summaryStore) RecordCooldown(ctx context.Context, id string, until time.Time, failure string) {
	stream := s.r.writesThroughOn(id)
	// Zero-deadline cooldown updates only replace the error text, which requires the direct store.
	if stream == nil || until.IsZero() {
		s.Store.RecordCooldown(ctx, id, until, failure)
		return
	}
	cooldown := workers.Cooldown{Until: unixSeconds(until)}
	if failure != "" {
		cooldown.Error = &failure
	}
	if err := summaryWrite(ctx, s.Store, stream, func() error {
		return workers.RecordCooldown(ctx, stream, cooldown)
	}); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to store compression cooldown for session")
	}
}

func (s summaryStore) ClearCooldown(ctx context.Context, id string) {
	stream := s.r.writesThroughOn(id)
	if stream == nil {
		s.Store.ClearCooldown(ctx, id)
		return
	}
	if err := summaryWrite(ctx, s.Store, stream, func() error {
		return workers.ClearCooldown(ctx, stream)
	}); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to clear compression cooldown for session")
	}
}

func (s summaryStore) RestoreCooldown(ctx context.Context, id string, snapshot sessions.CooldownSnapshot) error {
	stream := s.r.writesThroughOn(id)
	if stream == nil {
		return s.Store.RestoreCooldown(ctx, id, snapshot)
	}
	if err := snapshot.Check(); err != nil {
		return err
	}
	restore := workers.Snapshot{Exists: snapshot.Present}
	if !snapshot.Until.IsZero() {
		until := unixSeconds(snapshot.Until)
		restore.Until = &until
	}
	if snapshot.Error != "" {
		restore.Error = &snapshot.Error
	}
	return summaryWrite(ctx, s.Store, stream, func() error {
		return workers.RestoreCooldown(ctx, stream, restore)
	})
}

func (s summaryStore) SetCounter(ctx context.Context, id string, counter sessions.Counter, value int) error {
	stream := s.r.writesThroughOn(id)
	switch {
	case stream != nil && counter == sessions.CounterFallback:
		return summaryWrite(ctx, s.Store, stream, func() error {
			return workers.SetFallbackStreak(ctx, stream, max(value, 0))
		})
	case stream != nil && counter == sessions.CounterIneffective:
		return summaryWrite(ctx, s.Store, stream, func() error {
			return workers.SetIneffectiveCount(ctx, stream, max(value, 0))
		})
	}
	// Overload counters have no stream operation and go directly to the store.
	return s.Store.SetCounter(ctx, id, counter, value)
}

func (s summaryStore) SetRecovery(ctx context.Context, id string, deadline time.Time) error {
	stream := s.r.writesThroughOn(id)
	if stream == nil {
		return s.Store.SetRecovery(ctx, id, deadline)
	}
	// A deadline at or before the Unix epoch clears the recovery timer.
	var armed *float64
	if at := unixSeconds(deadline); at > 0 {
		armed = &at
	}
	return summaryWrite(ctx, s.Store, stream, func() error {
		return workers.SetRecoveryDeadline(ctx, stream, armed)
	})
}

func (s summaryStore) PatchAtTip(ctx context.Context, id string, patch map[string]any) (string, error) {
	stream := s.r.writesThroughOn(id)
	if stream == nil || !sidecarsOnly(patch) {
		return s.Store.PatchAtTip(ctx, id, patch)
	}
	if err := summaryWrite(ctx, s.Store, stream, func() error {
		return workers.PatchSidecars(ctx, stream, patch)
	}); err != nil {
		return "", err
	}
	return stream.At().Session, nil
}

func (s summaryStore) Update(ctx context.Context, id string, change sessions.Change) error {
	stream := s.r.writesThroughOn(id)
	rest := change
	rest.ModelConfig = nil
	// Route sidecar-only model config patches through the stream. All other updates go directly to the store.
	if stream == nil || !sidecarsOnly(change.ModelConfig) || !reflect.DeepEqual(rest, sessions.Change{}) {
		return s.Store.Update(ctx, id, change)
	}
	return summaryWrite(ctx, s.Store, stream, func() error {
		return workers.PatchSidecars(ctx, stream, change.ModelConfig)
	})
}

// sidecarsOnly reports whether patch is non-empty and contains only keys in workers.Sidecars.
func sidecarsOnly(patch map[string]any) bool {
	for key := range patch {
		if !slices.Contains(workers.Sidecars, key) {
			return false
		}
	}
	return len(patch) > 0
}

// summaryCoordination routes compression lock acquisition, renewal, and release through the run's receipt stream when active.
type summaryCoordination struct {
	authority.Coordination
	// Backing store used for epoch-migration retries.
	store sessions.Store
	r     *run
}

func (c summaryCoordination) TryCompressionLock(ctx context.Context, session, holder string, ttl time.Duration) (bool, error) {
	stream := c.r.writesThroughOn(session)
	if stream == nil {
		return c.Coordination.TryCompressionLock(ctx, session, holder, ttl)
	}
	return summaryAnswer(ctx, c.store, stream, func() (bool, error) {
		return workers.AcquireCompressionLock(ctx, stream, workers.Lease{Holder: holder, TTL: ttl.Seconds()})
	}, c.holds(ctx, stream, holder))
}

func (c summaryCoordination) RefreshCompressionLock(ctx context.Context, session, holder string, ttl time.Duration) (bool, error) {
	stream := c.r.writesThroughOn(session)
	if stream == nil {
		return c.Coordination.RefreshCompressionLock(ctx, session, holder, ttl)
	}
	return summaryAnswer(ctx, c.store, stream, func() (bool, error) {
		return workers.RenewCompressionLock(ctx, stream, workers.Lease{Holder: holder, TTL: ttl.Seconds()})
	}, c.holds(ctx, stream, holder))
}

// holds verifies whether holder owns the lock after a blind stream response.
func (c summaryCoordination) holds(ctx context.Context, stream *workers.Stream, holder string) func() (bool, error) {
	return func() (bool, error) {
		held, err := workers.CompressionLockHolder(ctx, stream)
		return err == nil && held == holder, err
	}
}

func (c summaryCoordination) ReleaseCompressionLock(ctx context.Context, session, holder string) error {
	if stream := c.r.writesThrough(); stream != nil {
		return summaryWrite(ctx, c.store, stream, func() error {
			return workers.CleanupCompressionLock(ctx, stream, session, holder)
		})
	}
	return c.Coordination.ReleaseCompressionLock(ctx, session, holder)
}

func (c summaryCoordination) CompressionLockHolder(ctx context.Context, session string) (string, error) {
	stream := c.r.writesThroughOn(session)
	if stream == nil {
		return c.Coordination.CompressionLockHolder(ctx, session)
	}
	read := func() (string, error) {
		return workers.CompressionLockHolder(ctx, stream)
	}
	return summaryAnswer(ctx, c.store, stream, read, read)
}

// lockSkipped marks the run as deferred due to lock contention and notifies the user once for automatic triggers.
func (a *Agent) lockSkipped(r *run, session, other string, ask compressing) {
	holder := cmp.Or(other, unreadHolder)
	r.mu.Lock()
	r.cx.deferred = "lock:" + holder
	r.mu.Unlock()
	log.Info().Msgf("Compression skipped: another compression owns the session lock (session=%s, holder=%s), leaving messages unchanged",
		session, holder)
	if ask.force || ask.beside {
		return
	}
	text := "⚠ Another summary of this session is already running, so this one was skipped. It will retry once the active one finishes."
	r.mu.Lock()
	repeat := r.cx.told == text
	r.cx.told = text
	r.mu.Unlock()
	if !repeat {
		a.tell(r, text)
	}
}

// watched runs compression under the idle/ceiling watchdog, falling back to fallback_chain[0] and deterministic summarization on stall.
func (a *Agent) watched(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, request *contexts.Request,
	restore func(), att *attemptLog, hold *summaryHold) (*contexts.Result, error) {
	idle := max(settings.GetDuration(contextsconfig.IdleTimeout), 0)
	ceiling := settings.GetDuration(contextsconfig.TotalCeiling)
	if idle <= 0 {
		return engine.Compress(ctx, env, request)
	}
	ceiling = max(ceiling, idle)
	// Expand watchdog limits to at least the helper task timeout when configured.
	if budget := a.summaryBudget(settings, env); budget > 0 {
		ceiling = max(ceiling, budget)
		idle = max(idle, min(budget, ceiling))
	}
	// Check window overflow and prior stalls before the first attempt so an unsendable request escalates immediately on stall.
	status := engine.Status()
	over := status.Window > 0 && request.Tokens > status.Window
	if over {
		ceiling = idle
	}
	escalate := over || status.Stalls >= 1
	clock := a.timing()
	began := clock.Now()
	// Shared deadline across attempts, extended by local prompt-reading time.
	var deadline atomic.Int64
	deadline.Store(began.Add(ceiling).UnixNano())
	first := a.attempt(ctx, env, engine, request, idle, &deadline, hold)
	if first.err != nil || first.result != nil {
		return first.result, first.err
	}
	if restore != nil {
		restore()
	}
	// Do not retry after context cancellation.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Tracks the final attempt outcome. Intermediate timeouts record commit_fence_cancelled, and terminal stalls record stall_interrupted.
	gaveUp := attemptEnd{status: "aborted", split: "aborted", failure: "commit_fence_cancelled"}
	last := gaveUp
	next := func() {
		a.logAttempt(ctx, r, settings, att, last)
		att.again()
	}
	ended := func(ran tried) attemptEnd {
		switch {
		case ran.refused:
			return attemptEnd{status: "aborted", split: "aborted", failure: "pool_saturated"}
		case ran.err != nil:
			return attemptEnd{status: "aborted", split: "aborted", failure: raisedClass(ctx, ran.err)}
		case ran.result != nil:
			return attemptEnd{status: "aborted", split: "aborted", failure: "no_progress", result: ran.result}
		}
		return gaveUp
	}
	// Warn when wedged workers have saturated the compression slot pool.
	saturated := func() {
		log.Warn().Msgf("Context compression pool saturated (%d workers busy), refusing new compression this cycle and continuing "+
			"without compression. Wedged workers are fence-cancelled and free their slot when they return. If this persists, check the "+
			"summary provider health.", compressionSlots)
	}
	remaining := time.Unix(0, deadline.Load()).Sub(clock.Now())
	switch {
	case !a.summaryEntry(settings, env):
		log.Info().Msg("Skipping compression stall fallback: the compression task has no fallback_chain entry")
	case remaining > 0:
		log.Warn().Msgf("Context compression stalled on the configured summary route, retrying once on fallback_chain[0] within %.1fs of "+
			"the shared pre-commit budget before continuing without compression", remaining.Seconds())
		next()
		retry := *request
		retry.Entry, retry.Bypass = true, true
		ran := a.attempt(ctx, env, engine, &retry, min(idle, remaining), &deadline, hold)
		switch {
		case ran.refused:
			saturated()
		case ran.err != nil:
			if ctx.Err() != nil {
				return nil, ran.err
			}
			log.Warn().Err(ran.err).Msg("Context compression fallback attempt on fallback_chain[0] failed")
		case ran.result != nil && ran.result.Record.Method != "none":
			log.Info().Msg("Context compression recovered on fallback_chain[0] after the primary summary route stalled")
			return ran.result, nil
		case ran.result != nil:
			log.Warn().Msg("Context compression fallback attempt on fallback_chain[0] did not compress anything, so compression was " +
				"skipped")
		}
		last = ended(ran)
		if restore != nil && !ran.refused {
			restore()
		}
	default:
		log.Info().Msg("Skipping compression stall fallback on fallback_chain[0]: the shared pre-commit ceiling is spent")
	}
	if escalate {
		log.Warn().Msg("Context compression stalled on every summary route, committing the deterministic summary (no summary model) " +
			"before continuing without compression")
		next()
		retry := *request
		retry.Deterministic, retry.Bypass = true, true
		// Deterministic fallback does not call a model, so give it a fresh ceiling budget.
		var own atomic.Int64
		own.Store(clock.Now().Add(ceiling).UnixNano())
		ran := a.attempt(ctx, env, engine, &retry, idle, &own, hold)
		if ran.refused {
			saturated()
		}
		if ran.err != nil && ctx.Err() != nil {
			return nil, ran.err
		}
		if ran.err == nil && ran.result != nil && ran.result.Record.Method != "none" {
			log.Warn().Msg("Context compression committed a deterministic fallback summary on deterministic after the primary summary " +
				"route stalled (no summary model produced output)")
			return ran.result, nil
		}
		last = ended(ran)
		if restore != nil && !ran.refused {
			restore()
		}
	}
	total, observed := first.total, first.observed
	if last.failure == gaveUp.failure && last.result == nil {
		last.failure = "stall_interrupted"
	}
	a.logAttempt(ctx, r, settings, att, last)
	waited := clock.Now().Sub(began)
	r.mu.Lock()
	r.cx.timedOut = true
	r.mu.Unlock()
	if store, err := a.store(); err == nil {
		a.stamp(store, r, "Summarizing older messages took too long.", sessions.ProvenanceCompressionTimeout)
	}
	if total {
		log.Warn().Msgf("Context compression reached its total ceiling after %.1fs (progress observed=%t), continuing without compression",
			waited.Seconds(), observed)
		engine.TimedOut("host compress_context total ceiling exhausted", "ceiling_exhausted", idle)
		after := ""
		if observed {
			after = ", though the summary had begun"
		}
		a.tell(r, fmt.Sprintf("⚠ Summarizing older messages hit its time limit of %s%s, so the session continues without it and no messages were "+
			"lost. Type /compress to try again, or /new for a new session.", strs.About(waited), after))
		return nil, nil
	}
	log.Warn().Msgf("Context compression made no progress for %.1fs (total wait %.1fs, ceiling %.1fs), continuing without compression",
		idle.Seconds(), waited.Seconds(), ceiling.Seconds())
	engine.TimedOut("host compress_context timeout (no summary progress)", "stalled", idle)
	a.tell(r, fmt.Sprintf("⚠ The summary model produced no output for %s, so the session continues without a summary and no messages were lost. Type "+
		"/compress to try again, /new for a new session, or check the summary model with /settings summaries.", strs.About(idle)))
	return nil, nil
}

// summaryBudget returns the configured helper task timeout for the active context engine, or 0 if none.
func (a *Agent) summaryBudget(settings *config.Config, env *contexts.Env) time.Duration {
	if env.Aux == nil || a.contexts == nil {
		return 0
	}
	kind, _ := a.contexts.Selected(settings)
	if kind.Task == "" {
		return 0
	}
	return max(env.Aux.Timeout(kind.Task), 0)
}

// summaryEntry reports whether the active context engine's helper task configures a fallback_chain entry.
func (a *Agent) summaryEntry(settings *config.Config, env *contexts.Env) bool {
	if env.Aux == nil || a.contexts == nil {
		return false
	}
	kind, _ := a.contexts.Selected(settings)
	if kind.Task == "" {
		return false
	}
	return slices.ContainsFunc(env.Aux.Chain(kind.Task), func(entry string) bool { return strings.TrimSpace(entry) != "" })
}

// remembering wraps an engine to fetch and cache a memory checkpoint inside the first watched compression attempt.
type remembering struct {
	contexts.Engine
	ask  func(ctx context.Context) (string, error)
	mu   sync.Mutex
	kept *string
}

func (e *remembering) Compress(ctx context.Context, env *contexts.Env, request *contexts.Request) (*contexts.Result, error) {
	e.mu.Lock()
	kept := e.kept
	e.mu.Unlock()
	if kept == nil {
		memory, err := e.ask(ctx)
		if err != nil {
			return nil, err
		}
		kept = &memory
		e.mu.Lock()
		e.kept = kept
		e.mu.Unlock()
	}
	// Abort if cancelled while waiting for the memory service so retries do not contend for the engine.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	asked := *request
	asked.Memory = *kept
	return e.Engine.Compress(ctx, env, &asked)
}

// summaryHold reference-counts the compression slot and lock across the main call and any fenced background attempts.
type summaryHold struct {
	a    *Agent
	slot bool
	lock *summaryLock
	mu   sync.Mutex
	// Active lock holders: the main compression plus any fenced runs retained past the total ceiling.
	holders int
}

// take acquires initial compression lock ownership.
func (h *summaryHold) take(lock *summaryLock) {
	h.lock, h.holders = lock, 1
}

// share increments the lock reference count and returns a release callback.
func (h *summaryHold) share() func() {
	h.mu.Lock()
	h.holders++
	h.mu.Unlock()
	return h.let
}

// let decrements the reference count and releases the underlying lock when it reaches zero.
func (h *summaryHold) let() {
	h.mu.Lock()
	h.holders--
	last := h.holders == 0
	h.mu.Unlock()
	if last {
		h.lock.release()
	}
}

// retain keeps the lock held for an orphaned run until it exits, the lock TTL elapses, or the agent shuts down.
func (h *summaryHold) retain(run *fencedRun) {
	let := sync.OnceFunc(h.share())
	returned := make(chan struct{})
	run.leave(func() {
		let()
		close(returned)
	})
	held := h.a.aside(func() {
		lapsed, stop := h.lock.clock.NewTimer(h.lock.ttl)
		defer stop()
		select {
		case <-returned:
		case <-lapsed:
		case <-h.a.ctx.Done():
		}
		let()
	})
	if !held {
		let()
	}
}

// release drops the main compression's lock reference and pool slot.
func (h *summaryHold) release() {
	if h.lock != nil {
		h.let()
	}
	if h.slot {
		<-h.a.slots
		h.slot = false
	}
}

// tried captures the result of a single watched compression attempt.
type tried struct {
	result          *contexts.Result
	total, observed bool
	refused         bool
	err             error
}

// runEnd holds the return values of engine.Compress.
type runEnd struct {
	result *contexts.Result
	err    error
}

// fencedRun tracks a compression goroutine and invokes cleanup callbacks when it exits.
type fencedRun struct {
	done chan runEnd
	mu   sync.Mutex
	over bool
	then []func()
}

// end delivers the compression result and invokes all registered cleanup callbacks.
func (f *fencedRun) end(got runEnd) {
	f.done <- got
	f.mu.Lock()
	f.over = true
	then := f.then
	f.then = nil
	f.mu.Unlock()
	for _, release := range then {
		release()
	}
}

// leave registers a callback to run when the goroutine exits, or invokes it immediately if already finished.
func (f *fencedRun) leave(release func()) {
	f.mu.Lock()
	if !f.over {
		f.then = append(f.then, release)
		f.mu.Unlock()
		return
	}
	f.mu.Unlock()
	release()
}

// attempt runs engine.Compress in a goroutine monitored against idle and deadline limits, orphaning wedged calls behind a fence.
func (a *Agent) attempt(ctx context.Context, env *contexts.Env, engine contexts.Engine, request *contexts.Request, idle time.Duration,
	deadline *atomic.Int64, hold *summaryHold) tried {
	if !hold.slot {
		select {
		case a.slots <- struct{}{}:
			hold.slot = true
		default:
			return tried{refused: true}
		}
	}
	running, cancel := context.WithCancel(ctx)
	defer cancel()
	clock := a.timing()
	started := clock.Now()
	var last atomic.Int64
	var observed, gone atomic.Bool
	last.Store(started.UnixNano())
	watched := *env
	watched.Progress = func() {
		if gone.Load() {
			return
		}
		last.Store(clock.Now().UnixNano())
		observed.Store(true)
		if env.Progress != nil {
			env.Progress()
		}
	}
	watched.Reading = func(spent time.Duration) {
		if gone.Load() {
			return
		}
		now := clock.Now().UnixNano()
		last.Store(now)
		for spent > 0 {
			at := deadline.Load()
			if now >= at || deadline.CompareAndSwap(at, at+int64(spent)) {
				break
			}
		}
		if env.Reading != nil {
			env.Reading(spent)
		}
	}
	if notify := env.Notify; notify != nil {
		watched.Notify = func(text string) {
			if !gone.Load() {
				notify(text)
			}
		}
	}
	run := &fencedRun{done: make(chan runEnd, 1)}
	go func() {
		result, err := compressedSafely(running, engine, &watched, request)
		run.end(runEnd{result, err})
	}()
	// Fence off and cancel the attempt, transferring the pool slot (and optionally the lock) if it exceeds grace.
	giveUp := func(retain bool, grace time.Duration) {
		gone.Store(true)
		cancel()
		if grace > 0 {
			graced, stop := clock.NewTimer(grace)
			defer stop()
			select {
			case <-run.done:
				return
			case <-graced:
			}
		}
		hold.slot = false
		run.leave(func() { <-a.slots })
		if retain && hold.lock != nil {
			hold.retain(run)
		}
		if grace > 0 {
			kept := ""
			if retain {
				kept = " and retaining the session compression lease until it exits so no new attempt overlaps it"
			}
			log.Warn().Msgf("Cancelled compression worker did not exit within %.1fs grace, orphaning it behind the poison fence (late result "+
				"will be discarded)%s", grace.Seconds(), kept)
		}
	}
	// Convert context.DeadlineExceeded into a stall result unless the parent context was cancelled.
	returned := func(got runEnd) tried {
		if got.err != nil && errors.Is(got.err, context.DeadlineExceeded) && ctx.Err() == nil {
			log.Info().Msgf("Context compression worker exited with %v, taking the stall path", got.err)
			return tried{observed: observed.Load()}
		}
		return tried{result: got.result, observed: observed.Load(), err: got.err}
	}
	for {
		now := clock.Now()
		quiet := now.Sub(time.Unix(0, last.Load()))
		wait := max(min(idle-quiet, time.Unix(0, deadline.Load()).Sub(now)), 5*time.Millisecond)
		woke, stop := clock.NewTimer(wait)
		select {
		case got := <-run.done:
			stop()
			return returned(got)
		case <-ctx.Done():
			stop()
			giveUp(false, cancelGrace)
			return tried{observed: observed.Load(), err: ctx.Err()}
		case <-woke:
		}
		select {
		case got := <-run.done:
			return returned(got)
		default:
		}
		now = clock.Now()
		quiet = now.Sub(time.Unix(0, last.Load()))
		limit := time.Unix(0, deadline.Load())
		if !now.Before(limit) {
			// Allow grace for unwinding at the total ceiling since the provider call may still be progressing.
			giveUp(true, min(cancelGrace, max(limit.Sub(started), 0)))
			return tried{total: true, observed: observed.Load()}
		}
		if quiet >= idle {
			// Abandon idle runs immediately without grace so stall fallback can start promptly.
			giveUp(false, 0)
			return tried{observed: observed.Load()}
		}
		log.Info().Msgf("Context compression still streaming after %.0fs (last progress %.1fs ago), extending wait (ceiling %.0fs)",
			now.Sub(started).Seconds(), quiet.Seconds(), limit.Sub(started).Seconds())
	}
}

// rejected checks whether a compression result is unusable (aborted, unchanged, or empty) and notifies the session unless quiet.
func (a *Agent) rejected(r *run, engine contexts.Engine, input []*sessionsv1.Message, result *contexts.Result, quiet bool) string {
	switch {
	case result.Aborted && quiet:
		engine.Settled(contexts.Outcome{})
		return "aborted"
	case result.Aborted && dataUseRefused(result.Failure):
		text := "⚠ Summarizing was skipped. " + dataUseNote + " No messages were dropped."
		r.mu.Lock()
		repeat := r.cx.told == text
		r.cx.told = text
		r.mu.Unlock()
		if !repeat {
			a.tell(r, text)
		}
		engine.Settled(contexts.Outcome{})
		return "aborted"
	case result.Aborted:
		failure := cmp.Or(maskedFailure(r.profileName(), result.Failure), "No reason provided.")
		r.mu.Lock()
		repeat := r.cx.told == failure
		r.cx.told = failure
		r.mu.Unlock()
		if !repeat {
			a.tell(r, fmt.Sprintf("⚠ The summary failed, so the session continues unchanged. %s\nType /compress to try again, or /new to start a "+
				"new session.", strs.Full(failure)))
		}
		engine.Settled(contexts.Outcome{})
		return "aborted"
	case same(input, result.Messages):
		log.Info().Msgf("Compression made no progress (session=%s), skipping boundary rewrite.", r.sessionID())
		engine.Settled(contexts.Outcome{Unchanged: true})
		return "unchanged"
	case len(result.Messages) == 0:
		log.Error().Msgf("context compression returned an empty transcript, refusing to rotate session=%s so the parent remains resumable",
			r.sessionID())
		if !quiet {
			a.tell(r, "The summary was empty, so the session continues unchanged.")
		}
		engine.Settled(contexts.Outcome{})
		return "empty"
	}
	return ""
}

// fellBack notifies the session once if compression fell back to deterministic mode or the main model.
func (a *Agent) fellBack(r *run, result *contexts.Result) {
	var text string
	switch {
	case result.Failure != "":
		text = "⚠ The summary failed, so a short note replaces the older messages. " + strs.Full(maskedFailure(r.profileName(), result.Failure))
	case result.AuxModel != "":
		log.Warn().Msgf("Configured compression model %s failed (%s), recovered using the main model.", result.AuxModel,
			maskedFailure(r.profileName(), cmp.Or(result.AuxFailure, "unknown error")))
		text = fmt.Sprintf("⚠ The summary model %s failed, so your main model generated the summary instead. Check its model "+
			"with /settings summaries.", result.AuxModel)
	default:
		return
	}
	r.mu.Lock()
	repeat := r.cx.told == text
	r.cx.told = text
	r.mu.Unlock()
	if !repeat {
		a.tell(r, text)
	}
}

// same reports whether two message slices are protobuf-equal.
func same(a, b []*sessionsv1.Message) bool {
	return slices.EqualFunc(a, b, func(x, y *sessionsv1.Message) bool { return proto.Equal(x, y) })
}

// splitKeep splits history into a prefix to compress and the last keep user-turn exchanges to preserve, or returns all of history if nothing can be split.
func splitKeep(history []*sessionsv1.Message, keep int) ([]*sessionsv1.Message, []*sessionsv1.Message) {
	boundary, seen := 0, 0
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].GetRole() == sessionsv1.Role_ROLE_USER {
			boundary, seen = i, seen+1
			if seen >= max(keep, 1) {
				break
			}
		}
	}
	if boundary == 0 {
		return history, nil
	}
	return history[:boundary], history[boundary:]
}

// rejoin concatenates head and tail while merging or bridging same-role boundaries.
func rejoin(head, tail []*sessionsv1.Message) []*sessionsv1.Message {
	if len(head) == 0 {
		return slices.Clone(tail)
	}
	out := slices.Clone(head)
	last, first := out[len(out)-1], tail[0]
	rest := tail
	if role := last.GetRole(); (role == sessionsv1.Role_ROLE_USER || role == sessionsv1.Role_ROLE_ASSISTANT) && role == first.GetRole() {
		if len(last.GetToolCalls()) == 0 && len(first.GetToolCalls()) == 0 && len(last.GetMedia()) == 0 && len(first.GetMedia()) == 0 {
			merged := contexts.Rewritten(last, contexts.Text(last)+"\n\n"+contexts.Text(first))
			merged.Absorbed = append(merged.Absorbed, first.GetUid())
			out[len(out)-1] = merged
			rest = tail[1:]
		} else {
			bridge := sessionsv1.Role_ROLE_USER
			if first.GetRole() == sessionsv1.Role_ROLE_USER {
				bridge = sessionsv1.Role_ROLE_ASSISTANT
			}
			out = append(out, &sessionsv1.Message{Role: bridge, ModelOnly: true, Display: "hidden"})
		}
	}
	return append(out, rest...)
}

// keepReply reinserts the latest user-visible assistant reply if compression dropped it, unless doing so breaks role alternation or prevents shrinking.
func keepReply(p pricing, original, list []*sessionsv1.Message, session string) []*sessionsv1.Message {
	at := -1
	for i := len(original) - 1; i >= 0; i-- {
		m := original[i]
		if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(m.GetToolCalls()) == 0 && !contexts.IsSummary(m) && strings.TrimSpace(contexts.Text(m)) != "" {
			at = i
			break
		}
	}
	if at < 0 {
		return list
	}
	reply := original[at]
	text := strings.TrimSpace(contexts.Text(reply))
	twin := func(m *sessionsv1.Message) bool {
		return m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(m.GetToolCalls()) == 0 && strings.TrimSpace(contexts.Text(m)) == text
	}
	if slices.ContainsFunc(list, twin) {
		return list
	}
	// Insert before the earliest surviving message that followed the reply in original.
	survived := map[string]int{}
	for i, m := range list {
		if uid := m.GetUid(); uid != "" {
			if _, seen := survived[uid]; !seen {
				survived[uid] = i
			}
		}
	}
	index := len(list)
	for _, m := range original[at+1:] {
		if i, ok := survived[m.GetUid()]; ok && m.GetUid() != "" {
			index = i
			break
		}
	}
	for _, i := range []int{index - 1, index} {
		if i >= 0 && i < len(list) && list[i].GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			log.Warn().Msg("Compression: engine folded away the just-delivered assistant reply and left a non-matching assistant row at " +
				"its slot. Not reinserting it, to keep strict role alternation (session=" + session + ").")
			return list
		}
	}
	anchor := contexts.Copy(reply)
	in, out := p.estimate(original), p.estimate(list)
	if out < in && in < out+p.estimate([]*sessionsv1.Message{anchor}) {
		log.Info().Msg("Compression: not reinserting the just-delivered assistant reply because it would stop this compaction from shrinking " +
			"the transcript (session=" + session + ").")
		return list
	}
	log.Info().Msgf("Compression: engine folded away the just-delivered assistant reply, reinserted it into the active set (session=%s).",
		session)
	return slices.Insert(slices.Clone(list), index, anchor)
}

// salvage asks the engine to shrink an oversized candidate below budget, trimming carried tool state if needed.
func salvage(p pricing, engine contexts.Engine, original, candidate []*sessionsv1.Message, heads []string, budget int) []*sessionsv1.Message {
	salvager, ok := engine.(contexts.Salvager)
	if !ok {
		return nil
	}
	out := salvager.Salvage(original, candidate, budget)
	if out == nil {
		return nil
	}
	if p.estimate(out) >= budget && len(heads) > 0 {
		for i := len(out) - 1; i >= 0; i-- {
			m := out[i]
			if m.GetRole() != sessionsv1.Role_ROLE_USER || !slices.ContainsFunc(heads, func(head string) bool { return strings.Contains(contexts.Text(m), head) }) {
				continue
			}
			text := contexts.Text(m)
			cut := len(text)
			for _, head := range heads {
				if at := strings.Index(text, head); at >= 0 {
					cut = min(cut, at)
				}
			}
			kept := strings.TrimSpace(text[:cut])
			if at := strings.Index(text, contexts.SkillReloadHeader); at >= 0 {
				kept = strings.TrimSpace(kept + "\n\n" + text[at:])
			}
			out = slices.Clone(out)
			if kept == "" && len(m.GetMedia()) == 0 {
				out = slices.Delete(out, i, i+1)
			} else {
				out[i] = contexts.Rewritten(m, kept)
			}
			break
		}
	}
	if !slices.ContainsFunc(out, func(m *sessionsv1.Message) bool { return m.GetRole() == sessionsv1.Role_ROLE_USER }) || p.estimate(out) >= budget {
		return nil
	}
	return out
}

// carry replaces older tool state blocks and appends current carried tool state and pruned-skill notices to the compacted messages.
func (a *Agent) carry(ctx context.Context, env *contexts.Env, list []*sessionsv1.Message) ([]*sessionsv1.Message, []string) {
	carried := a.tools.Carried(ctx, &tools.Env{Config: env.Config, Window: env.Window}, env.Session)
	if len(carried) == 0 {
		return list, nil
	}
	heads := make([]string, len(carried))
	for i, text := range carried {
		heads[i], _, _ = strings.Cut(text, "\n")
	}
	list = slices.Clone(list)
	for i := len(list) - 1; i >= 0; i-- {
		m := list[i]
		if m.GetRole() != sessionsv1.Role_ROLE_USER {
			continue
		}
		text := contexts.Text(m)
		stripped := text
		for _, head := range heads {
			if at := strings.Index(stripped, head); at >= 0 {
				stripped = strings.TrimSpace(stripped[:at])
			}
		}
		if stripped == text {
			continue
		}
		if stripped == "" && len(m.GetMedia()) == 0 {
			list = slices.Delete(list, i, i+1)
		} else {
			list[i] = contexts.Rewritten(m, stripped)
		}
	}
	block := strings.Join(carried, "\n\n")
	if notice := contexts.SkillReloadNotice(list); notice != "" {
		block += "\n\n" + notice
	}
	if n := len(list); n > 0 && contexts.RealUser(list[n-1]) {
		list[n-1] = contexts.Rewritten(list[n-1], contexts.Text(list[n-1])+"\n\n"+block)
		return list, heads
	}
	return append(list, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: block, ModelOnly: true, Display: "hidden"}), heads
}

// withUserTurn ensures the compacted list contains a user turn, reinserting the latest from original or a continuation marker.
func withUserTurn(original, list []*sessionsv1.Message) []*sessionsv1.Message {
	for _, m := range list {
		if contexts.RealUser(m) || contexts.IsSummary(m) && strings.Contains(contexts.Text(m), "[Restating the in-flight user request") {
			return list
		}
	}
	var anchor *sessionsv1.Message
	for i := len(original) - 1; i >= 0; i-- {
		if contexts.RealUser(original[i]) {
			anchor = contexts.Copy(original[i])
			break
		}
	}
	if anchor == nil {
		return append(slices.Clone(list), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: contexts.Continuation, ModelOnly: true, Display: "hidden"})
	}
	list = slices.Clone(list)
	for i, m := range list {
		if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && (i == 0 || list[i-1].GetRole() != sessionsv1.Role_ROLE_USER) {
			return slices.Insert(list, i, anchor)
		}
	}
	n := len(list)
	if n == 0 || list[n-1].GetRole() != sessionsv1.Role_ROLE_USER || contexts.IsSummary(list[n-1]) {
		return append(list, anchor)
	}
	merged := contexts.Rewritten(list[n-1], strings.TrimSpace(contexts.Text(anchor)+"\n\n"+contexts.Text(list[n-1])))
	merged.Absorbed = append(merged.Absorbed, anchor.GetUid())
	list[n-1] = merged
	return list
}

// commit persists the compacted messages in place or as a continuation session, routing through the receipt stream when active.
func (a *Agent) commit(ctx context.Context, r *run, store sessions.Store, env *contexts.Env, history, list []*sessionsv1.Message,
	revision int64, lock *summaryLock, inPlace bool) (string, error) {
	holder := lock.holder
	through := history[len(history)-1].GetId()
	stored := storable(history, list, inPlace)
	// Serialize transcript writes while committing compaction.
	r.writing.Lock()
	defer r.writing.Unlock()
	stream := r.writesThroughOn(env.Session)
	switch {
	case inPlace && stream != nil:
		return "", a.compactThrough(ctx, store, stream, env.Session, workers.Compaction{Messages: stored, Watermark: &through, Holder: &holder,
			HeldForCAS: casRows(history)})
	case inPlace:
		return "", store.Compact(ctx, env.Session, through, revision, stored, history, nil)
	case stream != nil:
		child, err := a.publishThrough(ctx, store, stream, env, history, stored, through, lock)
		if err != nil {
			return "", err
		}
		return child, a.moveOnto(ctx, r, child)
	}
	// Copy any messages appended after through onto the new continuation session.
	current, err := store.Messages(ctx, env.Session, sessions.Model)
	if err != nil {
		return "", err
	}
	for _, m := range current {
		if m.GetId() > through {
			copied := contexts.Copy(m)
			copied.Id = 0
			stored = append(stored, copied)
		}
	}
	child, err := store.Continue(ctx, env.Session, revision, &sessionsv1.Session{Model: env.Route.Model}, stored)
	if err != nil {
		return "", err
	}
	if err := a.moveOnto(ctx, r, child.GetId()); err != nil {
		return child.GetId(), err
	}
	return child.GetId(), nil
}

// compactThrough writes an in-place compaction through the receipt stream after verifying CAS row versions.
func (a *Agent) compactThrough(ctx context.Context, store sessions.Store, stream *workers.Stream, session string,
	compaction workers.Compaction) error {
	for key := range compaction.Patch {
		if !slices.Contains(workers.Sidecars, key) {
			return fault.Refuse(fault.ReasonInvalidParams, "model_config_patch", "patch contains a setting that compaction does not persist")
		}
	}
	if err := heldStill(ctx, store, session, compaction.HeldForCAS); err != nil {
		return err
	}
	result, blind, err := receipted(ctx, store, stream, func() (workers.ArchiveResult, error) {
		return workers.CompactTranscript(ctx, stream, compaction)
	})
	if err != nil {
		return err
	}
	if !blind {
		stampRows(compaction.Messages, result.Annotations)
	}
	return nil
}

// publishThrough creates and publishes a continuation session through the receipt stream under the compression lock.
func (a *Agent) publishThrough(ctx context.Context, store sessions.Store, stream *workers.Stream, env *contexts.Env,
	history, messages []*sessionsv1.Message, through int64, lock *summaryLock) (string, error) {
	if err := heldStill(ctx, store, env.Session, history); err != nil {
		return "", err
	}
	parent, err := store.Get(ctx, env.Session)
	if err != nil {
		// Retry once if reading the parent session fails.
		log.Debug().Err(err).Str("session", env.Session).Msg("Failed to read target session for continuation, retrying")
		if parent, err = store.Get(ctx, env.Session); err != nil {
			return "", err
		}
	}
	if parent.GetEnded() != nil && parent.GetEndReason() != sessions.EndImported {
		return "", fault.CompressionPublishRefused(env.Session, "The session "+env.Session+" ended before its summary was saved, so nothing "+
			"was written.")
	}
	publication := workers.NewPublication(sessions.NewID(time.Now(), sessions.DefaultHex), parent.GetSurface(), messages)
	if model := env.Route.Model; model != "" {
		publication.Model = &model
	}
	holder := lock.holder
	publication.Holder, publication.Refresh, publication.TTL = &holder, true, lock.ttl.Seconds()
	publication.Watermark = &through
	result, blind, err := receipted(ctx, store, stream, func() (workers.PublishResult, error) {
		return workers.PublishCompressionChild(ctx, stream, publication)
	})
	if err != nil {
		return "", err
	}
	if !blind {
		stampRows(messages, result.Annotations)
	}
	// The stream advances to the continuation session as soon as the publish commits.
	return stream.At().Session, nil
}

// heldStill returns sessions.ErrStale if any message in held was deleted or modified in place since it was read.
func heldStill(ctx context.Context, store sessions.Store, session string, held []*sessionsv1.Message) error {
	current, err := store.Messages(ctx, session, sessions.Model)
	if err != nil {
		return err
	}
	versions := make(map[int64]string, len(current))
	for _, m := range current {
		versions[m.GetId()] = m.GetVersion()
	}
	for _, m := range held {
		if m.GetId() <= 0 {
			continue
		}
		version, active := versions[m.GetId()]
		if !active {
			return sessions.ErrStale
		}
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_TOOL:
			if m.GetVersion() != "" && m.GetVersion() != version {
				return sessions.ErrStale
			}
		}
	}
	return nil
}

// casRows strips message bodies to minimal CAS metadata (id, role, uid, version) to keep stream payloads compact.
func casRows(held []*sessionsv1.Message) []*sessionsv1.Message {
	out := make([]*sessionsv1.Message, 0, len(held))
	for _, m := range held {
		if m.GetVersion() == "" {
			out = append(out, m)
			continue
		}
		out = append(out, &sessionsv1.Message{Id: m.GetId(), Role: m.GetRole(), Uid: m.GetUid(), Version: m.GetVersion()})
	}
	return out
}

// stampRows applies row annotations returned by a transcript write to messages in order.
func stampRows(messages []*sessionsv1.Message, notes []workers.Annotation) {
	for i, note := range notes {
		if i < len(messages) && messages[i] != nil && note.Row != nil {
			annotate(messages[i], note)
		}
	}
}

// storable prepares messages for persistence, preserving matching prefixes in place and zeroing IDs on new or rewritten entries.
func storable(history, list []*sessionsv1.Message, inPlace bool) []*sessionsv1.Message {
	out := make([]*sessionsv1.Message, len(list))
	same := inPlace
	for i, m := range list {
		if same = same && i < len(history) && proto.Equal(unmarked(m), unmarked(history[i])); same {
			out[i] = m
			continue
		}
		copied := contexts.Copy(m)
		copied.Id = 0
		if inPlace {
			copied.ModelOnly = true
		}
		out[i] = copied
	}
	return out
}

// unmarked returns a copy of m with transient alternation-repair metadata cleared.
func unmarked(m *sessionsv1.Message) *sessionsv1.Message {
	if m.GetMerged() == 0 && m.GetUnnamed() == 0 && len(m.GetRetired()) == 0 && len(m.GetAbsorbedIds()) == 0 {
		return m
	}
	out := contexts.Copy(m)
	out.Merged, out.Unnamed, out.Retired, out.AbsorbedIds = 0, 0, nil, nil
	return out
}

// moveOnto transfers run ownership, approval state, and watch streams to the continuation session.
func (a *Agent) moveOnto(ctx context.Context, r *run, next string) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	previous := r.sessionID()
	if previous == next {
		return nil
	}
	// Ensure this process owns the continuation session before transferring the run.
	if err := store.Own(ctx, next); err != nil {
		return err
	}
	mode := a.approvals.SessionMode(previous)
	a.mu.Lock()
	delete(a.runs, previous)
	a.runs[next] = r
	if started, ok := a.life.turns[previous]; ok {
		delete(a.life.turns, previous)
		a.life.turns[next] = started
	}
	a.carryNotesLocked(previous, next)
	a.mu.Unlock()
	r.mu.Lock()
	r.session.Store(&next)
	r.system, r.kept = nil, nil
	r.mu.Unlock()
	profile := r.profileName()
	a.cacheCarry(previous, next)
	a.staging.carry(previous, next)
	a.examples.carry(previous, next)
	a.carryCloses(previous, next)
	a.carryWaits(profile, previous, next)
	// Refresh tool pins for the new session on the next turn.
	a.refreshPin(ctx, r, store)
	a.approvals.Restore(a.settings(r), next, mode)
	a.approvals.Watch(next, func() { a.prompted(r, next) })
	a.approvals.WatchDeliverable(next, func() bool { return a.canAnswer(r, server.RequestApproval) })
	// Carry session-scoped approvals over to the continuation session.
	a.approvals.Continue(previous, next, "The conversation continued in a new session after its context was compressed.")
	if a.contexts != nil {
		a.contexts.Move(previous, next)
	}
	a.moveViews(profile, previous, next)
	a.stir()
	log.Info().Msgf("Compression continued session %s in %s", previous, next)
	r.mu.Lock()
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Continued{Continued: next}})
	r.mu.Unlock()
	return nil
}

// compacted invalidates cached prompts and tool state after a successful compaction and notifies watchers.
func (a *Agent) compacted(ctx context.Context, r *run, settings *config.Config, store sessions.Store, session string) {
	if _, _, err := store.RefreshPrompts(ctx, session); err != nil {
		log.Debug().Str("session", session).Err(err).Msg("Failed to request prompt rebuild for session")
	}
	r.mu.Lock()
	r.system, r.kept = nil, nil
	r.cx.rebuild = true
	r.mu.Unlock()
	// Invalidate tool schema pins because the provider prompt cache was reset.
	a.refreshPin(ctx, r, store)
	a.anchor(r, nil)
	a.tools.Compacted(settings, session)
	a.changed(r)
	a.activity(r, settings, compactionDone, false)
}

// maskedFailure redacts derived secrets from a helper-model error message.
func maskedFailure(profile, text string) string {
	return redact.Derived(profile, strings.TrimSpace(text))
}
