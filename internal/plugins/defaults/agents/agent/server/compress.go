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
	// Wait for a compression the watchdog gave up on to let go before going on without it
	cancelGrace = 5 * time.Second
	// Longest the activity stamp of a summary may take to land in the store, whatever stopped the turn
	stampWait = 10 * time.Second
	// Compressions running at once over every session, beyond which one is refused for the cycle
	compressionSlots = 4
	// Recent exchanges a manual compression of the start of the session keeps whole, and the most it keeps
	keepLast    = 2
	maxKeepLast = 100
)

// What the watchdog of the compressions and their locks tell time by
type agentClock interface {
	Now() time.Time
	// NewTimer sends the time on fire once d passed; stop keeps it from firing and reports whether it had not fired
	NewTimer(d time.Duration) (fire <-chan time.Time, stop func() bool)
	// WithTimeout is context.WithTimeout on this clock
	WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
}

// Real time, which every agent tells time by unless a test gives it a clock of its own
type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) NewTimer(d time.Duration) (<-chan time.Time, func() bool) {
	timer := time.NewTimer(d)
	return timer.C, timer.Stop
}

func (realClock) WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}

// timing returns the clock of the agent, real time when it holds none
func (a *Agent) timing() agentClock {
	if a.clock == nil {
		return realClock{}
	}
	return a.clock
}

// One compression the session asks for
type compressing struct {
	// What asked: preflight, pre_api, post_tool, idle, overflow, engine_preflight, manual or cleanup
	trigger string
	// Size of the request in tokens as last measured
	tokens int
	focus  string
	// Asked for by the user, which no trigger, backoff or guard holds off
	force bool
	// The cooldown after a failed summary is not consulted
	bypass     bool
	aggressive bool
	// Exchanges at the end kept whole outside the compression, 0 to compress the whole session
	keep int
	// Made beside the session's own work, such as the cleanup of a chat before a reply: on an engine of its own, whatever the engine's
	// trigger says, tried once within the limits given in place of the settings', stored in the session's place whatever the settings
	// say, and what failed left for whoever asked to tell
	beside        bool
	idle, ceiling time.Duration
	// Why the provider refused the request the compression makes room for (a provider.Reason of the request's size), empty when no
	// refusal asked for it
	overflow string
}

// What a compression came to
type compressed struct {
	// The session's messages were changed, and whether in a new session
	stored  bool
	rotated bool
	// Why nothing was stored: blocked, lock, saturated, rotated, aborted, unchanged, empty, refused, stale, failed or timeout. Empty when
	// stored
	reason string
	// One made beside the session's work was given up for the whole taking longer than its limit, rather than for the summary's silence
	overran bool
	// Messages the model held before and holds after, the after equal to the before when nothing was stored
	before, after []*sessionsv1.Message
	result        *contexts.Result
}

// Compresses the session's messages with its engine under the session's compression lock and the watchdog, storing the result in
// place or in a continuation of the session. A root turn calls it with the turn lease of its conversation held, which enter took, so the
// lock is taken inside the lease as upstream takes it, and neither is taken twice
func (a *Agent) compress(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, ask compressing) (
	out compressed, err error) {
	// Every attempt leaves one record, and one that raised before it logged its own leaves the record of what raised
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
	// While the run writes the session through a receipt stream, the summary's reopen, its lock and its reads of the session's record and
	// chain are writes of that stream, as upstream's worker sends them
	summary := summaryOf(store, r)
	// A session that a summary ended with no continuation after it, such as one imported without its lineage, takes messages again before
	// it is summarized (upstream _reopen_orphaned_parent). That is done before the lock is taken, since a summary lock keeps the session
	// closed, this summary's own too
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
	// One summary of the session at a time, in this process or in any other that shares the store: the summary holds the session's
	// compression lock in the store until it returns, and one that finds the lock held is deferred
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
	// The summary runs under the lock's context, which a renewal of the lock that finds the store file replaced ends, and the summary then
	// returns that failure of the store
	defer func() {
		if err != nil {
			err = lock.failure(parent, err)
		}
	}()
	ctx = lock.ctx
	// A summary that took the lock after another one continued the session moves onto the continuation, since holding the lock does not
	// prove the session is still the one the conversation goes on in. A session whose chain can't be read is not summarized this cycle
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
		// What works beside the session leaves moving it on to its own work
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
				log.Info().Msgf("Skipping automatic compression re-entry: transient guard active (%s, session=%s, last failure: %s) "+
					"— will retry after the backoff lapses; /compress forces an immediate retry", why, env.Session,
					cmp.Or(status.Blocked, "unknown"))
			}
			// A gate that held the summary off names why; a session below the trigger is no attempt at all
			if why != "" {
				a.logBypassed(parent, r, settings, att, "blocked", "not_applicable", blockedClass(why))
			} else {
				att.logged = true
			}
			return out, nil
		}
	}
	// Where the transcript stands is read before its messages, so a change of them in place before the summary is stored refuses it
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
	// The memory service of the profile is handed what is about to be folded away first, keeps what matters of it and hands the summary
	// what it keeps. A durable checkpoint the settings ask for that can't be kept stops the compaction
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
	// The session shows that it is being summarized from here on, stamped again as the summary makes headway, until the summary ends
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
		// A stored compaction leaves its done line up until the turn goes on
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
			// A summary made before a reply that was given up held the reply for as long as it ran
			a.stamp(store, r, "Summarizing before the reply was given up.", sessions.ProvenanceCompressionTurnhold)
			a.logAttempt(parent, r, settings, att, attemptEnd{status: "aborted", split: "aborted", failure: "commit_fence_cancelled"})
		}
		// The watchdog recorded each try it gave up as it gave it up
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
	a.fellBack(r, result)
	if len(kept) > 0 {
		list = rejoin(list, kept)
	}
	p := r.pricing()
	list = keepReply(p, history, list, env.Session)
	list, heads := a.carry(env, list)
	list = withUserTurn(history, list)
	if original, candidate := p.estimate(history), p.estimate(list); candidate > original {
		if salvaged := salvage(p, engine, history, list, heads, original); salvaged != nil {
			log.Info().Msgf("Compression salvage recovered a shrinking transcript (session=%s, ~%s -> ~%s tokens)", env.Session,
				strs.Thousands(original), strs.Thousands(p.estimate(salvaged)))
			list = salvaged
		}
	}
	if grown := p.estimate(list) > p.estimate(history); grown {
		log.Warn().Msgf("Compression refused: compressed transcript would be larger than the original (session=%s, ~%s -> ~%s tokens); "+
			"keeping the original transcript unchanged", env.Session, strs.Thousands(p.estimate(history)),
			strs.Thousands(p.estimate(list)))
		if !ask.beside {
			a.tell(r, "Nothing was summarized, because the summary came out longer than the messages it would replace. No message was lost.")
		}
		engine.Settled(contexts.Outcome{Refused: true})
		a.logAttempt(parent, r, settings, att, attemptEnd{status: "aborted", split: "aborted", failure: "would_grow", result: result})
		out.reason = "refused"
		return out, nil
	}
	// The lock is renewed right before the summary is stored, so it can't lapse while the store writes, and a summary whose lock another
	// summary took while it ran stores nothing (upstream renews and checks the lease in the write that stores the summary). A lost lock
	// goes the way of a store that failed below
	committing := clock.Now()
	inPlace := ask.beside || settings.GetBool(contextsconfig.InPlace)
	rotated, err := "", lock.renew(ctx)
	if err == nil {
		rotated, err = a.commit(ctx, r, store, env, history, list, revision, lock, inPlace)
	}
	if err != nil {
		// A continuation that was made before a later step failed holds the summary all the same, which the record counts as stored; an
		// in-place write is all or nothing, and a continuation that was never made leaves the session as it was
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
			// A stop that kept the summary from being stored leaves the engine as it was before the attempt; a continuation made before the
			// stop holds the summary, which settles as a store that failed after it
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
		// The transcript was changed in place while the summary was made, or the session ended, was continued or was deleted meanwhile, so
		// the summary of what it held then is let go. The next compression summarizes what it holds now. A stream that took no write
		// because an earlier one failed is a failure of the store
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
	// What follows the stored summary belongs to the turn, whatever becomes of the lock from here on
	ctx = parent
	left := p.sized(list)
	engine.Settled(contexts.Outcome{Stored: true, Size: left})
	// The messages the summary replaced are memory no longer used, which goes back to the system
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

// stamp keeps the run's activity in the store: a compression stamp at most every sessions.ActivityHeartbeat, a terminal one at once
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
	// While the run writes the session through a receipt stream, the stamp is a write of that stream, fenced with the turn's other writes
	if stream := r.writesThroughOn(id); stream != nil {
		err = summaryWrite(ctx, store, stream, func() error {
			return workers.TouchActivity(ctx, stream, workers.Activity{Description: &text, Provenance: &provenance})
		})
	} else {
		err = store.Touch(ctx, id, time.Time{}, text, provenance)
	}
	if err != nil {
		log.Debug().Err(err).Str("session", id).Msg("The session activity stamp was not stored")
	}
}

// unstamp takes the heartbeat of a summary off the session once the summary ended, so the session stops showing that it is being
// summarized. A stamp of a summary that timed out or was held stays, and so does any other activity. While the run writes the session
// through a receipt stream, the clear is a write of that stream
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
		log.Debug().Err(err).Str("session", id).Msg("The session activity stamp of a summary was not cleared")
	}
}

// Reopens the session when a summary ended it and no continuation follows it, and reports whether it stays closed, with the holder of the
// summary lock on it, empty when none can be read: a live summary lock keeps it closed, and so does another live process that runs it. A
// session that did not end for compression, and one that a continuation follows, which the summary moves onto, report open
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
		log.Warn().Msgf("Compression recovery: reopened the orphaned session %s, which no continuation follows", session)
		return false, "", nil
	}
	other, err := store.Coordination().CompressionLockHolder(ctx, session)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("Could not read who holds the compression lock of the session")
	}
	return true, other, nil
}

// Whether a run on the session may move onto the tip of its chain that another summary made: the tip has not ended, holds messages the
// model reads, and is still the tip once they are read (upstream _adopt_live_compression_child). A tip the store does not have is never
// taken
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

// summaryOf returns the store a summary of the run and the run's compressor work on (summaryStore), nil for no store
func summaryOf(store sessions.Store, r *run) sessions.Store {
	if store == nil || r == nil {
		return store
	}
	return summaryStore{Store: store, r: r}
}

// summaryStore is the store a summary of the run and the run's compressor work on. While the run writes a session through a receipt
// stream, the summary state of that session goes through the stream, fenced and exactly once with the turn's other writes, as upstream's
// RuntimeSessionStore sends it: the compression lock (summaryCoordination), the reopen of a session a summary ended, the failure cooldown,
// the fallback and ineffective counts, the recovery deadline and the keys of the model settings a session keeps beside its conversation
// (workers.Sidecars), and the record and the tip of the chain the summary reads. Every other call, and every call for a session the
// stream does not write, is the store's own
type summaryStore struct {
	sessions.Store
	r *run
}

func (s summaryStore) Coordination() authority.Coordination {
	return summaryCoordination{Coordination: s.Store.Coordination(), store: s.Store, r: s.r}
}

// summaryWrite runs one write of a summary that answers nothing on the stream as the turn's other writes run (receipted), so a write
// refused for an epoch this process no longer holds lands once the execution moved to the live one
func summaryWrite(ctx context.Context, store sessions.Store, stream *workers.Stream, write func() error) error {
	_, _, err := receipted(ctx, store, stream, func() (struct{}, error) {
		return struct{}{}, write()
	})
	return err
}

// summaryAnswer runs one operation of a summary that answers a value on the stream as summaryWrite does. An operation that landed without
// its answer when the execution moved to the live epoch is answered by again, which reads what it left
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
	// A reopen that landed without its answer reopened the session when the session is open now, since only an ended one is reopened
	return summaryAnswer(ctx, s.Store, stream, func() (bool, error) {
		return workers.ReopenOrphanedCompression(ctx, stream)
	}, func() (bool, error) {
		read, err := workers.CompressionContext(ctx, stream, id)
		return err == nil && read.Session.GetEnded() == nil, err
	})
}

func (s summaryStore) RecordCooldown(ctx context.Context, id string, until time.Time, failure string) {
	stream := s.r.writesThroughOn(id)
	// A record without a deadline replaces the failure text alone, which no operation of the stream does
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
		log.Warn().Str("session", id).Err(err).Msg("The compression wait of the session could not be stored")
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
		log.Warn().Str("session", id).Err(err).Msg("The compression wait of the session could not be cleared")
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
	// The overload count has no operation of the stream, as upstream's worker sends none, so the store keeps it
	return s.Store.SetCounter(ctx, id, counter, value)
}

func (s summaryStore) SetRecovery(ctx context.Context, id string, deadline time.Time) error {
	stream := s.r.writesThroughOn(id)
	if stream == nil {
		return s.Store.SetRecovery(ctx, id, deadline)
	}
	// A deadline at or before the Unix epoch disarms the clock, as the store's own SetRecovery takes it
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
	// A change of the model settings alone goes through the stream (upstream patch_session_model_config), any other through the store
	if stream == nil || !sidecarsOnly(change.ModelConfig) || !reflect.DeepEqual(rest, sessions.Change{}) {
		return s.Store.Update(ctx, id, change)
	}
	return summaryWrite(ctx, s.Store, stream, func() error {
		return workers.PatchSidecars(ctx, stream, change.ModelConfig)
	})
}

// sidecarsOnly reports whether the patch names at least one key and only keys the stream patches, those a session keeps beside its
// conversation (workers.Sidecars)
func sidecarsOnly(patch map[string]any) bool {
	for key := range patch {
		if !slices.Contains(workers.Sidecars, key) {
			return false
		}
	}
	return len(patch) > 0
}

// summaryCoordination is the coordination a summary of the run holds the compression lock of a session through. While the run writes
// the session through a receipt stream, the take, the renewal and the read of the holder are writes of that stream, and while the run
// writes through a stream at all the release is one too, the release of the lock of a session the run left for its continuation included
// (upstream release_compression_lock). Every other verb is the store's own
type summaryCoordination struct {
	authority.Coordination
	// Store the coordination belongs to, which gives the live epoch a refused write of the stream moves to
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

// holds answers a take or a renewal of the lock that landed without its answer: the lock is the holder's when the stream reads it so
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

// Defers a summary that another summary of the session holds off, the holder of that summary's lock given when it is known: the turn
// hears why its compression did not run, and the session is told once while it stays deferred for that. A summary the user asked for is
// answered by whoever asked, and one made beside the session's work tells nothing
func (a *Agent) lockSkipped(r *run, session, other string, ask compressing) {
	holder := cmp.Or(other, unreadHolder)
	r.mu.Lock()
	r.cx.deferred = "lock:" + holder
	r.mu.Unlock()
	log.Info().Msgf("Compression skipped: another compression holds the session's lock (session=%s, holder=%s), so its messages stay "+
		"unchanged", session, holder)
	if ask.force || ask.beside {
		return
	}
	text := "⚠ Another summary of this session is already running, so this one was skipped. It is tried again once that one finishes."
	r.mu.Lock()
	repeat := r.cx.told == text
	r.cx.told = text
	r.mu.Unlock()
	if !repeat {
		a.tell(r, text)
	}
}

// Runs the engine's compression under the watchdog: given up once the summary makes no headway for the idle limit, or the whole takes
// longer than the ceiling, then tried once on the first entry of the summary model's fallback chain and once more with a summary built
// without a model, after an earlier stall the engine counts or at once when the request is over the model's window (upstream
// run_compress_context_with_progress_timeout). Nil and no error when every try was given up. Each try that ends without the result returned
// is recorded as it ends, the next one under an id of its own, so att names the try whose result or error is returned
func (a *Agent) watched(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, request *contexts.Request,
	restore func(), att *attemptLog, hold *summaryHold) (*contexts.Result, error) {
	idle := max(settings.GetDuration(contextsconfig.IdleTimeout), 0)
	ceiling := settings.GetDuration(contextsconfig.TotalCeiling)
	if idle <= 0 {
		return engine.Compress(ctx, env, request)
	}
	ceiling = max(ceiling, idle)
	// A summary call may take as long as its helper task allows, the task's floor counted, and the watchdog gives it that much at least
	if budget := a.summaryBudget(settings, env); budget > 0 {
		ceiling = max(ceiling, budget)
		idle = max(idle, min(budget, ceiling))
	}
	// Read before the first try runs, so its own stall never counts: a request over the window of the engine's model can't be sent without
	// the compaction, so its wait is held to one idle limit and its first stall goes on to the summary built without a model, as does any
	// stall after an earlier one no summary that worked cleared
	status := engine.Status()
	over := status.Window > 0 && request.Tokens > status.Window
	if over {
		ceiling = idle
	}
	escalate := over || status.Stalls >= 1
	clock := a.timing()
	began := clock.Now()
	// The budget the tries share, which time a local server spends reading a summary's prompt pushes back
	var deadline atomic.Int64
	deadline.Store(began.Add(ceiling).UnixNano())
	first := a.attempt(ctx, env, engine, request, idle, &deadline, hold)
	if first.err != nil || first.result != nil {
		return first.result, first.err
	}
	if restore != nil {
		restore()
	}
	// A stop is no stalled route, so no retry starts after it
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// How the last try ended, recorded once it is known whether another follows: a try the watchdog gave up is a host timeout while
	// another follows, and a stall once the timeout below holds summaries off after it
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
	// A retry finds no slot free while the tries given up still hold theirs, and every other compression holds the rest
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
		// No summary call to stall on, so the try has a budget of its own rather than what the routes that stalled left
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
		a.tell(r, fmt.Sprintf("⚠ Summarizing older messages hit its time limit of %s%s, so the session goes on without it and no message was "+
			"lost. Type /compress to try again, or /new for a new session.", strs.About(waited), after))
		return nil, nil
	}
	log.Warn().Msgf("Context compression made no progress for %.1fs (total wait %.1fs, ceiling %.1fs), continuing without compression",
		idle.Seconds(), waited.Seconds(), ceiling.Seconds())
	engine.TimedOut("host compress_context timeout (no summary progress)", "stalled", idle)
	a.tell(r, fmt.Sprintf("⚠ The summary model gave no output for %s, so the session goes on without a summary and no message was lost. Type "+
		"/compress to try again, /new for a new session, or check the summary model with /settings summaries.", strs.About(idle)))
	return nil, nil
}

// The time a summary call of the session's engine may take: the timeout of the helper task its kind names, never below the floor the task
// declares. 0 for an engine that calls no helper model, and outside a turn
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

// Whether the summary task of the session's engine names an entry of its own fallback chain, which a stalled summary is tried once on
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

// The session's engine with the memory service asked first within the try, so the watchdog gives up a service that never answers as it gives
// up a summary (upstream asks it inside the worker, _run_summary_phase). The answer one try got serves the tries after it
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
	// A try given up while the service answered starts no compression, which would take the engine from the try after it
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	asked := *request
	asked.Memory = *kept
	return e.Engine.Compress(ctx, env, &asked)
}

// What a summary holds until it returns: a slot of the compression pool and the session's compression lock. A run the watchdog gave up on
// that has not returned takes over the slot, and after the total ceiling holds the lock too, which is let go once the summary and every such
// run let go of it
type summaryHold struct {
	a    *Agent
	slot bool
	lock *summaryLock
	mu   sync.Mutex
	// Holders of the lock: the summary until it returns, and each run given up at the total ceiling until it returns
	holders int
}

// take holds the lock for the summary
func (h *summaryHold) take(lock *summaryLock) {
	h.lock, h.holders = lock, 1
}

// share hands a hold of the lock to a run given up at the total ceiling, and returns what lets go of it
func (h *summaryHold) share() func() {
	h.mu.Lock()
	h.holders++
	h.mu.Unlock()
	return h.let
}

// let lets go of one hold of the lock, the lock itself with the last
func (h *summaryHold) let() {
	h.mu.Lock()
	h.holders--
	last := h.holders == 0
	h.mu.Unlock()
	if last {
		h.lock.release()
	}
}

// retain hands a hold of the lock to a run given up at the total ceiling, let go once the run returns, a lifetime of the lock passed or the
// agent closes, so a run that never returns can't keep the session from being summarized again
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

// release lets go of what the summary holds itself
func (h *summaryHold) release() {
	if h.lock != nil {
		h.let()
	}
	if h.slot {
		<-h.a.slots
		h.slot = false
	}
}

// What one compression run under the watchdog came to: its result or error, or nil once given up with whether the deadline gave it up and
// whether the summary made any headway. refused is a run that found no slot of the pool free, which never started
type tried struct {
	result          *contexts.Result
	total, observed bool
	refused         bool
	err             error
}

// What a compression run ended with
type runEnd struct {
	result *contexts.Result
	err    error
}

// One compression run on a goroutine of its own, which ends when the engine returns: what it ended with, and what it lets go of then that
// the summary handed over when the watchdog gave the run up
type fencedRun struct {
	done chan runEnd
	mu   sync.Mutex
	over bool
	then []func()
}

// end hands over what the run ended with and lets go of what it took over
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

// leave hands release to the run, which calls it once it returned, at once when it returned already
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

// One compression run against the idle limit and the deadline, given in Unix nanoseconds, on the slot of the pool the summary holds, or a
// free one when a run given up took that over. Time a local server spends reading the summary's prompt pushes the deadline back by as much
// and counts as headway, so a slow read never counts against the limit; a deadline already passed stays passed. A run given up is left
// behind the poison fence (upstream run_compress_context_with_progress_timeout, _release_cancelled_worker): its context is cancelled, and
// its headway, prompt reading and notices reach nothing from then on. A stalled run is left at once, as the retry needs a prompt return; one
// that reached the deadline or a stop gets cancelGrace to return, and one still running after it takes over the slot and, at the deadline,
// the compression lock, so no other summary overlaps a provider call that may still be in flight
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
		result, err := engine.Compress(running, &watched, request)
		run.end(runEnd{result, err})
	}()
	// Gives the run up: it is fenced off and cancelled, given grace to return, and left holding the slot, and the lock when retain asks,
	// when it did not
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
	// The result of a run that returned as the watchdog woke counts, as a run that returned before it woke does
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
			// A run cancelled at the total ceiling may be unwinding a provider call that still makes headway, so it gets the grace, within
			// the ceiling, to return before it is left
			giveUp(true, min(cancelGrace, max(limit.Sub(started), 0)))
			return tried{total: true, observed: observed.Load()}
		}
		if quiet >= idle {
			// A run silent for the idle limit is hung, and the retry needs a prompt return, so it is left at once
			giveUp(false, 0)
			return tried{observed: observed.Load()}
		}
		log.Info().Msgf("Context compression still streaming after %.0fs (last progress %.1fs ago), extending wait (ceiling %.0fs)",
			now.Sub(started).Seconds(), quiet.Seconds(), limit.Sub(started).Seconds())
	}
}

// Why a compression's result is not to be stored: the engine aborted it, it changed nothing or left nothing. Empty when it may be stored.
// Quiet leaves telling the session of it to whoever asked for the compression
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
		failure := cmp.Or(maskedFailure(r.profileName(), result.Failure), "No reason was given.")
		r.mu.Lock()
		repeat := r.cx.told == failure
		r.cx.told = failure
		r.mu.Unlock()
		if !repeat {
			a.tell(r, fmt.Sprintf("⚠ The summary failed, so the session goes on unchanged. %s\nType /compress to try again, or /new to start a "+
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
			a.tell(r, "The summary came back empty, so the session goes on unchanged.")
		}
		engine.Settled(contexts.Outcome{})
		return "empty"
	}
	return ""
}

// Tells the session once that the summary fell back to a built one, or that the summary model failed and the main model stood in
func (a *Agent) fellBack(r *run, result *contexts.Result) {
	var text string
	switch {
	case result.Failure != "":
		text = "⚠ The summary failed, so a short note replaces the older messages. " + strs.Full(maskedFailure(r.profileName(), result.Failure))
	case result.AuxModel != "":
		log.Warn().Msgf("Configured compression model %s failed (%s), recovered using the main model.", result.AuxModel,
			maskedFailure(r.profileName(), cmp.Or(result.AuxFailure, "unknown error")))
		text = fmt.Sprintf("⚠ The summary model %s failed, so your main model made the summary instead. Check its model "+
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

// Whether two lists hold the same messages
func same(a, b []*sessionsv1.Message) bool {
	return slices.EqualFunc(a, b, func(x, y *sessionsv1.Message) bool { return proto.Equal(x, y) })
}

// Start of the session to compress and the end kept whole: from the keep-th last message of the user on. The whole session and nothing
// kept when that would leave nothing to compress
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

// Compressed start followed by the end kept whole, a seam of two messages of the same side merged or bridged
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

// The compacted list with the newest reply the user was shown put back where the engine folded it away, so the answer just given stays
// in the context. As it is when the reply is there, its place can't be found or it would stop the compaction shrinking the transcript as p
// prices it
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
	// The reply goes before the first of the messages after it in the original that survived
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

// A compaction that came out larger than what it replaces shrunk under that by its engine, the state carried after it cut down to its
// skill reload notice when that is not enough, weighed as p prices them. nil when it can't be brought under it or would lose the user's turn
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

// The compacted list with what the session's tools keep put back after it, such as its task list, and a note naming the skills it
// pruned. Older copies of those texts replaced. The first lines of the texts carried, which mark them
func (a *Agent) carry(env *contexts.Env, list []*sessionsv1.Message) ([]*sessionsv1.Message, []string) {
	carried := a.tools.Carried(&tools.Env{Config: env.Config, Window: env.Window}, env.Session)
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

// The compacted list keeping a turn of the user: as it is when it holds one, otherwise with the newest one of the original put back without
// breaking the turns' alternation, otherwise with the marker that tells the model to go on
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

// Stores the compacted list: in place of the session's messages up to the one given, as inPlace says, or in a new session continuing it;
// the id of the new session, empty for in place. Either is refused with sessions.ErrStale when a message read was changed in place since
// the revision it was read at. Messages stored after the ones the summary read, while it was made, follow the summary in either. While the
// run writes through a receipt stream, the compaction or the publication is the next write of that stream under the summary's lock, and
// a publication moves the stream's execution onto the new session, where the rest of the turn writes through it
func (a *Agent) commit(ctx context.Context, r *run, store sessions.Store, env *contexts.Env, history, list []*sessionsv1.Message,
	revision int64, lock *summaryLock, inPlace bool) (string, error) {
	holder := lock.holder
	through := history[len(history)-1].GetId()
	stored := storable(history, list, inPlace)
	// No other change of the transcript is written or told while the compaction is stored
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
	// The session that ends keeps what it stored meanwhile, and the new session takes copies of it after the summary, as Compact puts
	// those messages after the summary in place. With the transcript held, nothing more is stored before the new session is made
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

// compactThrough stores an in-place compaction of the session as the next write of the stream. A message read for it that the model reads
// no longer, or that was changed in place since, refuses it with sessions.ErrStale before it is sent, as the store's own Compact refuses
// it, and so does a settings patch with a key no compaction keeps, so a compaction the store would refuse takes no place in the stream.
// The compaction's messages take the row state the store gave them
func (a *Agent) compactThrough(ctx context.Context, store sessions.Store, stream *workers.Stream, session string,
	compaction workers.Compaction) error {
	for key := range compaction.Patch {
		if !slices.Contains(workers.Sidecars, key) {
			return fault.Refuse(fault.ReasonInvalidParams, "model_config_patch", "the patch names a setting a compaction does not keep")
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

// publishThrough stores the publication of the continuation of the session as the next write of the stream, under the summary's lock,
// which the write renews and checks, and returns the session the stream writes from then on. The continuation starts with the
// messages given, and copies of the messages the session stored after through follow them. A message read for the summary that the model
// reads no longer, or that was changed in place since, refuses it with sessions.ErrStale before it is sent, and a session that ended for
// any reason but an import with fault.ErrCompressionPublishRefused, as the store's own Continue refuses them
func (a *Agent) publishThrough(ctx context.Context, store sessions.Store, stream *workers.Stream, env *contexts.Env,
	history, messages []*sessionsv1.Message, through int64, lock *summaryLock) (string, error) {
	if err := heldStill(ctx, store, env.Session, history); err != nil {
		return "", err
	}
	parent, err := store.Get(ctx, env.Session)
	if err != nil {
		// A read that failed costs no summary: the record is read again for the surface the publication names (upstream
		// _parent_deliberately_ended fails open)
		log.Debug().Err(err).Str("session", env.Session).Msg("The session a summary continues could not be read, so it is read again")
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
	// The stream follows the publication onto the continuation as it lands, also one that landed without its answer
	return stream.At().Session, nil
}

// heldStill refuses with sessions.ErrStale when a stored message of held is no longer one the model reads, or when a user, assistant or
// tool message of them that carries the version it was read at was changed in place since, the rule the store's own Compact applies to
// the messages a summary read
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

// casRows returns the messages a compaction compares with their rows before it writes, each cut to what the compare reads, so the payload
// of a long transcript stays within workers.MaxPayload: the id, role, uid and the version it was read at, the whole message when it
// carries no version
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

// stampRows gives each message the row state a transcript write answered for it, the notes in the order of the messages
func stampRows(messages []*sessionsv1.Message, notes []workers.Annotation) {
	for i, note := range notes {
		if i < len(messages) && messages[i] != nil && note.Row != nil {
			annotate(messages[i], note)
		}
	}
}

// Messages to store in place of the session's: those at the start the same as stored kept by their ids, copies of the rest for the model
// alone when the user still sees the originals. Copies of all of them for a new session. A copy keeps the time its message was said, and a
// message the compaction made new is stamped when it is stored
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

// The message without the marks the repair of alternating messages leaves, which no store keeps
func unmarked(m *sessionsv1.Message) *sessionsv1.Message {
	if m.GetMerged() == 0 && m.GetUnnamed() == 0 && len(m.GetRetired()) == 0 && len(m.GetAbsorbedIds()) == 0 {
		return m
	}
	out := contexts.Copy(m)
	out.Merged, out.Unnamed, out.Retired, out.AbsorbedIds = 0, 0, nil, nil
	return out
}

// Moves the run onto the session its conversation goes on in after a compression continued it there: the session is this process's to run,
// and the approvals and the windows watching it go with it. A receipt stream whose publication made the continuation goes on writing it
func (a *Agent) moveOnto(ctx context.Context, r *run, next string) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	previous := r.sessionID()
	if previous == next {
		return nil
	}
	// The store gave the continuation to this process as it made it. One found already made is taken here
	if err := store.Own(ctx, next); err != nil {
		return err
	}
	yolo := a.approvals.Yolo(previous)
	a.mu.Lock()
	delete(a.runs, previous)
	a.runs[next] = r
	if started, ok := a.life.turns[previous]; ok {
		delete(a.life.turns, previous)
		a.life.turns[next] = started
	}
	a.mu.Unlock()
	r.mu.Lock()
	r.session.Store(&next)
	r.system, r.kept = nil, nil
	r.mu.Unlock()
	a.cacheCarry(previous, next)
	// The continuation takes the tools whole at its next turn, never the pin it was copied with
	a.refreshPin(ctx, r, store)
	a.approvals.Restore(next, yolo)
	a.approvals.Watch(next, func() {
		event := approvalsEvent(a.approvals.Pending(next))
		r.mu.Lock()
		defer r.mu.Unlock()
		r.publish(event)
	})
	// What the user allowed for the rest of the conversation goes on in the new session, and nothing is kept of the one it left
	a.approvals.Continue(previous, next, "The conversation continued in a new session after its context was compressed.")
	if a.contexts != nil {
		a.contexts.Move(previous, next)
	}
	a.stir()
	log.Info().Msgf("Compression continued session %s in %s", previous, next)
	r.mu.Lock()
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Continued{Continued: next}})
	r.mu.Unlock()
	return nil
}

// What follows a stored compaction: the prompt built again, the tools told the model no longer holds what they showed, and the user
// shown where the context was compacted
func (a *Agent) compacted(ctx context.Context, r *run, settings *config.Config, store sessions.Store, session string) {
	if _, _, err := store.RefreshPrompts(ctx, session); err != nil {
		log.Debug().Str("session", session).Err(err).Msg("Could not ask for the session's prompt to be built again")
	}
	r.mu.Lock()
	r.system, r.kept = nil, nil
	r.cx.rebuild = true
	r.mu.Unlock()
	// The tools are taken whole at the next turn, as the provider's prompt cache no longer holds what the requests carried
	a.refreshPin(ctx, r, store)
	a.anchor(r, nil)
	a.tools.Compacted(settings, session)
	a.changed(r)
	a.activity(r, settings, compactionDone, false)
}

// Failure of a helper model's call, such as a summary's, a title's or a side question's, with what may be secret in it masked, for the
// person to read
func maskedFailure(profile, text string) string {
	return redact.Derived(profile, strings.TrimSpace(text))
}
