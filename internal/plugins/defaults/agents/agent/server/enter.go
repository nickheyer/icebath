package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/memory"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// fits rejects sessions exceeding MaxResumeMessages across all segments (0 disables the check), returning *sessions.ResumeTooLarge.
func (a *Agent) fits(session *sessionsv1.Session) error {
	limit := int64(a.config.GetInt(sessionsconfig.MaxResumeMessages))
	if limit <= 0 {
		return nil
	}
	store, err := a.store()
	if err != nil {
		return err
	}
	_, err = store.ResumeSize(a.ctx, session.GetId(), limit, false)
	return err
}

// Terminal turn outcomes recorded in the admission ledger.
const (
	turnComplete = "complete"
	turnStopped  = "stopped"
	turnFailed   = "error"
	// Provider safety refusal where the turn was already removed from model history.
	turnRefused = "refused"
)

// turnClaim stores the admission ledger claim, worker execution stream, and per-turn state until settlement.
type turnClaim struct {
	key, admission string
	fence          authority.Fence
	mark, seq      int64
	wants          *wants
	stream         *workers.Stream
	// Original author for a reclaimed turn, or zero value for interactive users.
	author tools.Author
	// Single-turn flags and voice mode a reclaimed turn was admitted with (finite.go, turnsurface.go).
	flags  turnFlags
	voiced bool
	// Chat message a reclaimed turn answers and the chat sender it asks for approvals, both zero for a turn no chat message started.
	answers string
	asker   approvals.Asker
	// Guards transfers map between turn steering and claim settlement.
	passing sync.Mutex
	// Map of steered admission IDs to whether an agent read them, used at settlement to mark steered, interrupted, or re-queued.
	transfers map[string]bool
	// Snapshot of turn state captured for admission settlement (requires r.mu).
	kept turnKept
}

// turnKept stores turn outcomes and error metadata for admission settlement.
type turnKept struct {
	// Hook turn view, or nil if the turn never started.
	turn *turning
	// Storage fault cause if persistence failed.
	cause fault.Cause
	// Whether transform_llm_output hooks rewrote the reply and its original text.
	transformed bool
	original    string
	// Guardrail verdict that stopped the turn, if any.
	guardrail map[string]any
	// Failure reason, retryability, and redacted error text for failed turns.
	reason    string
	retryable bool
	failure   string
}

// guardrailOf formats a guardrail verdict for the settled turn result without exposing raw call arguments.
func guardrailOf(v *verdict) map[string]any {
	if v == nil {
		return nil
	}
	kept := map[string]any{"action": v.action, "code": v.code, "message": v.message, "tool_name": v.tool, "count": v.count}
	if v.hash != "" {
		kept["signature"] = map[string]any{"tool_name": v.tool, "args_hash": v.hash}
	}
	return kept
}

// claimAnswer stores the result of ClaimTurn and its reserved worker execution scope.
type claimAnswer struct {
	claimed *authority.ClaimedAdmission
	moved   bool
	scope   workers.Scope
}

// turnEntry carries the execution kind and room member guard for the upcoming turn.
type turnEntry struct {
	kind   workers.Kind
	hosted authority.MemberGuard
}

// claimTries bounds retries when dropping orphaned queue entries or re-checking cut-short turns.
const claimTries = 4

// behindCut wraps a claim refusal caused by earlier cut-short turns awaiting /continue or /discard.
type behindCut struct{ error }

func (b *behindCut) Unwrap() error { return b.error }

// enter acquires concurrency limits, session gate, conversation lease, admission claim, and execution stream for one turn, returning a
// cleanup function that settles the turn with its outcome.
func (a *Agent) enter(ctx context.Context, r *run, admission string) (func(outcome string), error) {
	// A profile a plugin runs elsewhere runs no reply here, also for a session opened before the profile was marked.
	if refused := profile.RunsElsewhere(a.config.In(r.profileName())); refused != "" {
		a.unstarted(r, admission)
		return nil, errors.New(refused)
	}
	// A reply that starts in a folder that is gone fails every command and file tool, so the folder is repaired first: a removed
	// worktree is rebuilt where it was (workspace.go), and any other missing folder is replaced (workdir.go).
	if !a.rebuildDir(ctx, r) {
		a.healDir(ctx, r)
	}
	// A folder that changed between replies was moved by the user, so the session keeps it (workdir.go).
	a.lookedAt(ctx, r)
	a.mu.Lock()
	life := a.lifeLocked()
	// Subagent turns run within their parent's turn concurrency slot.
	if limit := a.config.GetInt(sessionsconfig.MaxConcurrent); limit > 0 && len(life.turns) >= limit && r.child == nil {
		count := len(life.turns)
		a.mu.Unlock()
		a.unstarted(r, admission)
		return nil, fmt.Errorf("icebath is already replying in %s (concurrency limit reached).", strs.Count(count, "session"))
	}
	id := r.sessionID()
	life.turns[id] = time.Now()
	a.mu.Unlock()
	leave := sync.OnceFunc(func() {
		a.mu.Lock()
		if a.life != nil {
			delete(a.life.turns, id)
			delete(a.life.turns, r.sessionID())
		}
		a.mu.Unlock()
	})
	// What enter took is let go on every way out but the turn it hands back, a panic included; each release runs once (crash.go).
	var open func()
	var lease *turnLease
	handed := false
	defer func() {
		if handed {
			return
		}
		lease.release()
		if open != nil {
			open()
		}
		leave()
	}()
	// Wait for any prior released run's turn to finish before starting.
	open, err := life.gates.enter(ctx, id)
	if err != nil {
		leave()
		a.unstarted(r, admission)
		return nil, err
	}
	r.mu.Lock()
	in, root := r.entering, r.child == nil
	r.entering = turnEntry{}
	r.mu.Unlock()
	// Finish any leftover execution from the previous root turn before starting.
	if root {
		a.endLeft(ctx, r)
		// This acquires the conversation turn lease so only one process executes turns at a time.
		if lease, err = a.leaseTurn(ctx, r); err != nil {
			open()
			leave()
			a.unstarted(r, admission)
			return nil, err
		}
	}
	// This claims the admission before writing any messages so ledger refusals abort early.
	c, err := a.claimTurn(ctx, r, admission, in)
	if err != nil {
		lease.release()
		open()
		leave()
		return nil, err
	}
	var stream *workers.Stream
	switch {
	case c != nil:
		stream = c.stream
	case root:
		// Unclaimed root turns start their own turn execution.
		if stream, err = a.startTurn(ctx, r, in.kind); err != nil {
			lease.release()
			open()
			leave()
			return nil, err
		}
	}
	// If a prior summary moved the conversation to a continuation session, switch to it before writing.
	if stream != nil && stream.At().Session != r.sessionID() {
		if err := a.moveOnto(ctx, r, stream.At().Session); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to move turn to continuation session")
		}
	}
	lease.keep(r)
	r.mu.Lock()
	r.claimed, r.stream, r.lease = c, stream, lease
	r.mu.Unlock()
	if stream != nil {
		// Route background unit ledger writes through the turn's execution stream while active.
		a.async.executing(r, stream)
	}
	// This starts the liveness watchdog, which abandons the lease if the turn stalls.
	unwatch := a.watchTurn(r, lease, root)
	handed = true
	return func(outcome string) {
		unwatch()
		// A panic while settling still lets go of the lease, the gate and the concurrency slot; each release runs once (crash.go).
		defer func() {
			lease.release()
			open()
			leave()
		}()
		r.mu.Lock()
		if r.claimed == c {
			r.claimed = nil
		}
		if r.stream == stream {
			r.stream = nil
		}
		if r.lease == lease {
			r.lease = nil
		}
		r.mu.Unlock()
		if stream != nil {
			// Detach background unit writes before ending or settling the execution stream.
			a.async.executing(r, nil)
		}
		// Treat non-error exits with a failing verdict as failed turns.
		r.mu.Lock()
		exit := r.turnExit
		r.mu.Unlock()
		if verdict, ok := agentfailure.ExitOf(exit); ok && verdict.Fails && outcome == turnComplete {
			outcome = turnFailed
		}
		a.settleTurn(r, c, outcome)
		r.mu.Lock()
		r.turnID, r.turnRow, r.turnExit = "", 0, ""
		r.turnAnswers, r.turnUnasked = "", false
		r.mu.Unlock()
		if c == nil && stream != nil {
			a.finishTurn(r, stream)
		}
		// Complete turns supersede earlier cut-short turns.
		if outcome == turnComplete {
			a.supersede(r, c)
		}
		// Wait for settlement and execution finish writes before opening the gate and releasing the session.
		if c != nil || stream != nil {
			_ = r.ledger.settled(context.WithoutCancel(a.ctx))
		}
		// Follow any continuation session published during the turn or execution finish.
		a.followStream(r, stream)
		// This releases the conversation lease after all turn writes complete.
		lease.release()
		open()
		leave()
		r.mu.Lock()
		r.life.active = time.Now()
		title := r.life.title
		r.life.title = nil
		if title != nil {
			a.aside(title)
		}
		if len(r.life.clients) == 0 {
			a.park(r, a.config.GetDuration(sessionsconfig.KeptAfterReply))
		}
		r.mu.Unlock()
	}, nil
}

// takeReclaimed pops a reclaimed turnClaim matching key, or returns nil.
func (r *run) takeReclaimed(key string) *turnClaim {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.reclaimed
	if c == nil || c.key != key {
		return nil
	}
	r.reclaimed = nil
	return c
}

// claimTurn claims the turn's admission row and reserves its worker execution, handling room member checks, cut-short blocks, and
// out-of-order queue items.
func (a *Agent) claimTurn(ctx context.Context, r *run, admission string, in turnEntry) (*turnClaim, error) {
	if admission == "" {
		return nil, nil
	}
	if c := r.takeReclaimed(admission); c != nil {
		return c, nil
	}
	if err := r.ledger.settled(ctx); err != nil {
		a.unstarted(r, admission)
		return nil, err
	}
	store, err := a.store()
	if err != nil {
		r.ledger.forget(admission)
		return nil, err
	}
	session := r.sessionID()
	row, failure := rowOf(ctx, store, &r.ledger, session, admission)
	switch {
	case ctx.Err() != nil:
		a.unstarted(r, admission)
		return nil, ctx.Err()
	case failure != nil && refusedFor(failure):
		r.ledger.forget(admission)
		return nil, a.turnRefusal(ctx, r, failure)
	case row == "":
		// Run without a ledger claim if the store failed to persist the input.
		r.ledger.forget(admission)
		return nil, nil
	}
	if in.hosted != nil {
		if err := a.lookAtMember(ctx, store, r, session, row, in.hosted); err != nil {
			if refusedFor(err) {
				r.ledger.forget(admission)
			} else {
				a.unstarted(r, admission)
			}
			return nil, err
		}
	}
	// This binds the execution claim to the input's principal.
	principal, _, _ := keyed(admission)
	pid, birth := a.identity()
	reserve := workers.Reserve{Admission: row, Principal: principal, Profile: r.profileName(), PID: pid, Birth: birth,
		Secret: workers.NewSecret()}
	kind := cmp.Or(in.kind, workers.KindCompute)
	for tries := range claimTries {
		got, err := fenced(ctx, store, func(epoch authority.Epoch) (claimAnswer, error) {
			reserve.Epoch = epoch
			claimed, moved, scope, err := store.Workers().ClaimTurn(ctx, reserve, session, kind, nil)
			return claimAnswer{claimed: claimed, moved: moved, scope: scope}, err
		})
		if err != nil {
			if ctx.Err() != nil {
				a.unstarted(r, admission)
				return nil, ctx.Err()
			}
			if !blocking(err) {
				log.Warn().Str("session", session).Err(err).Msg("Failed to claim turn in session store")
				break
			}
			// Stay queued behind listed cut-short turns, or wait if the listing cannot be read.
			if cutShort(err) {
				cut, unread := cutOff(ctx, store, session)
				if unread != nil || len(cut) > 0 {
					return nil, &behindCut{a.turnRefusal(ctx, r, err)}
				}
				if tries+1 < claimTries {
					continue
				}
			}
			return nil, a.turnRefusal(ctx, r, err)
		}
		if got.claimed != nil {
			c := &turnClaim{key: admission, admission: row, fence: got.claimed.Fence(), mark: got.claimed.TranscriptMark,
				seq: got.claimed.Seq}
			if proof, err := got.scope.Claim(reserve.Claimant()); err == nil {
				c.stream = a.openStream(ctx, store, r, workers.Opening{Execution: got.scope.Execution, Session: got.scope.Session,
					Generation: got.scope.Generation, Proof: proof}, principal)
			}
			return c, nil
		}
		// Drop orphaned front-of-queue entries and retry the claim.
		if !got.moved || !a.dropFront(ctx, store, r, session) {
			break
		}
	}
	// Cancel unclaimed queue entries before starting or if cancelled.
	cancelRow(context.WithoutCancel(ctx), store, session, row)
	r.ledger.forget(admission)
	return nil, nil
}

// lookAtMember runs the room GuardExecute check before claiming the turn, cancelling the row on member refusal.
func (a *Agent) lookAtMember(ctx context.Context, store sessions.Store, r *run, session, row string, hosted authority.MemberGuard) error {
	if err := hosted.Ready(ctx); err != nil {
		return err
	}
	release, err := hosted.Hold(ctx, authority.GuardExecute)
	switch {
	case err == nil:
		release()
		return nil
	case errors.Is(err, authority.MemberRefused()):
		cancelRow(context.WithoutCancel(ctx), store, session, row)
		return a.turnRefusal(ctx, r, err)
	}
	return err
}

// Conversation lease refresh interval, RPC timeout, expiry safety margin, and release retry interval.
const (
	leaseRefresh         = time.Minute
	leaseRefreshPatience = 20 * time.Second
	leaseExpiryMargin    = 2 * time.Second
	leaseReleaseRetry    = time.Second
)

// Turn lease status and failure messages.
const (
	leaseWaitNote  = "Another icebath is running a turn in this conversation, so this turn waits for it to finish."
	leaseLostNote  = "Another icebath took over this conversation, so this turn stopped. Send your message again to continue here."
	leaseStaleNote = "The session store could not renew this conversation's lease in time, so this turn stopped to keep the conversation " +
		"intact. Send your message again to continue."
)

// errLeaseWait is returned when waiting for an active conversation turn lease times out.
var errLeaseWait = errors.New("Another icebath ran a turn in this conversation for longer than this turn could wait, so this turn did not " +
	"start. Send it again once that turn finishes.")

// turnLease tracks an active conversation lease in the session store. A nil turnLease is a no-op when the store is unavailable.
type turnLease struct {
	a       *Agent
	store   sessions.Store
	session string
	holder  string
	done    chan struct{}
	once    sync.Once
	// mu protects deadline and active.
	mu       sync.Mutex
	deadline time.Time
	active   bool
}

// leaseTurn acquires a conversation turn lease for a root turn, notifying clients while waiting.
func (a *Agent) leaseTurn(ctx context.Context, r *run) (*turnLease, error) {
	store, err := a.store()
	if err != nil {
		return nil, nil
	}
	l := &turnLease{a: a, store: store, session: r.sessionID(), holder: authority.LeaseHolder(a.sessions.Key(), strs.Random(16)),
		done: make(chan struct{}), active: true}
	wait := authority.DefaultLeaseWait()
	waited, shown := false, false
	wait.OnWait = func(so time.Duration) {
		if !shown {
			r.mu.Lock()
			a.notify(r, leaseWaitNote)
			r.mu.Unlock()
		}
		waited, shown = true, true
		r.waiting(fmt.Sprintf("⏳ Still waiting for the other turn in this conversation to finish, %s so far.", strs.About(so)))
	}
	// Contended writes without a lease holder may still have advanced the conversation.
	wait.OnContended = func() { waited = true }
	// Record start time before acquiring so the computed deadline is never later than the stored expiry.
	taken := time.Now()
	took, err := authority.AcquireTurnLease(ctx, store.Coordination(), l.session, l.holder, wait)
	if shown {
		r.waiting("")
	}
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil && refusedFor(err):
		return nil, a.turnRefusal(ctx, r, err)
	case err != nil:
		log.Warn().Str("session", l.session).Err(err).Msg("Failed to acquire conversation turn lease")
		return nil, nil
	case !took:
		return nil, errLeaseWait
	}
	l.deadline = taken.Add(authority.TurnLeaseTTL)
	if expiry, err := store.Coordination().TurnLeaseExpiry(ctx, l.session, l.holder); err == nil && !expiry.IsZero() {
		l.deadline = expiry
	}
	if !waited {
		return l, nil
	}
	// Follow any continuation created while waiting for the lease.
	target, err := store.ResumeTarget(ctx, l.session)
	if err == nil && target != "" && target != l.session {
		err = a.moveOnto(ctx, r, target)
	}
	if err != nil {
		l.release()
		return nil, err
	}
	return l, nil
}

// keep starts the background lease-refresh loop.
func (l *turnLease) keep(r *run) {
	if l != nil {
		l.a.aside(func() { l.refresh(r) })
	}
}

// refresh renews the turn lease until released or expired, stopping the turn if the lease is lost or cannot be renewed in time.
func (l *turnLease) refresh(r *run) {
	a := l.a
	tick := time.NewTicker(leaseRefresh)
	defer tick.Stop()
	for {
		select {
		case <-l.done:
			return
		case <-a.ctx.Done():
			return
		case <-tick.C:
		}
		l.mu.Lock()
		deadline, active := l.deadline, l.active
		l.mu.Unlock()
		// Stop renewing once the watchdog abandons the turn.
		if !active {
			return
		}
		// Differentiate lease expiration from takeover by another process.
		note := leaseStaleNote
		if patience := min(leaseRefreshPatience, time.Until(deadline)-leaseExpiryMargin); patience > 0 {
			stamp := time.Now()
			held, err := l.store.Coordination().RefreshTurnLease(a.ctx, l.session, l.holder, authority.TurnLeaseTTL, patience)
			switch {
			case err == nil && held:
				l.mu.Lock()
				l.deadline = stamp.Add(authority.TurnLeaseTTL)
				l.mu.Unlock()
				continue
			case err == nil:
				note = leaseLostNote
			case time.Now().Before(deadline):
				log.Debug().Str("session", l.session).Err(err).Msg("Failed to refresh conversation turn lease")
				continue
			}
		}
		l.mu.Lock()
		if l.active {
			log.Error().Str("session", l.session).Msg("Conversation turn lease lost during active turn, stopping turn")
			r.mu.Lock()
			a.notify(r, note)
			r.halts(hooks.StopLeaseLost)
			r.mu.Unlock()
		}
		l.mu.Unlock()
		return
	}
}

// abandon stops lease renewal after a watchdog stall so the lease expires naturally before release.
func (l *turnLease) abandon() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.active = false
	l.mu.Unlock()
}

// release relinquishes the turn lease and retries until completion or deadline if the store rejects it.
func (l *turnLease) release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		l.mu.Lock()
		l.active = false
		deadline := l.deadline
		l.mu.Unlock()
		close(l.done)
		a := l.a
		ctx := context.WithoutCancel(a.ctx)
		if err := l.store.Coordination().ReleaseTurnLease(ctx, l.session, l.holder); err == nil {
			return
		}
		a.aside(func() {
			retry := time.NewTicker(leaseReleaseRetry)
			defer retry.Stop()
			for time.Now().Before(deadline) {
				select {
				case <-a.ctx.Done():
					return
				case <-retry.C:
				}
				err := l.store.Coordination().ReleaseTurnLease(ctx, l.session, l.holder)
				if err == nil {
					return
				}
				log.Debug().Str("session", l.session).Err(err).Msg("Failed to release conversation turn lease")
			}
		})
	})
}

// identity returns the current process PID and start timestamp in Unix seconds.
func (a *Agent) identity() (int, float64) {
	pid, birth := os.Getpid(), 0.0
	if self := a.sessions.Self(); self != nil {
		process := self.Process()
		if process.PID > 0 {
			pid = process.PID
		}
		if !process.Started.IsZero() {
			birth = float64(process.Started.UnixNano()) / 1e9
		}
	}
	return pid, birth
}

// openStream opens the worker receipt stream for a turn, or returns nil if the store fails.
func (a *Agent) openStream(ctx context.Context, store sessions.Store, r *run, opening workers.Opening,
	principal authority.Principal) *workers.Stream {
	settings := a.settings(r)
	pid, birth := a.identity()
	opening.Process = a.sessions.Key()
	opening.Claim = workers.ChildClaim{Profile: r.profileName(), PID: pid, Birth: birth, Principal: principal,
		Children: max(maxChildren(settings), 1), Depth: maxSpawnDepth(settings)}
	stream, err := workers.NewStream(ctx, store.Workers(), opening)
	if err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to open turn receipt stream")
		return nil
	}
	return stream
}

// startTurn registers an execution for an unclaimed root turn and opens its stream, returning nil on store failure.
func (a *Agent) startTurn(ctx context.Context, r *run, kind workers.Kind) (*workers.Stream, error) {
	store, err := a.store()
	if err != nil {
		return nil, nil
	}
	session, secret := r.sessionID(), workers.NewSecret()
	record, err := fenced(ctx, store, func(epoch authority.Epoch) (workers.Record, error) {
		return store.Workers().StartTurn(ctx, epoch, workers.TurnExecution(session), session, cmp.Or(kind, workers.KindCompute), secret)
	})
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil && refusedFor(err):
		return nil, a.turnRefusal(ctx, r, err)
	case err != nil:
		log.Warn().Str("session", session).Err(err).Msg("Failed to start turn execution in session store")
		return nil, nil
	}
	r.mu.Lock()
	principal := a.principalOf(r)
	r.mu.Unlock()
	stream := a.openStream(ctx, store, r, workers.Opening{Execution: record.Execution, Session: record.Session,
		Generation: record.Generation, Proof: secret}, principal)
	if stream == nil {
		at := workers.Ident{Epoch: record.Epoch, Execution: record.Execution, Session: record.Session, Generation: record.Generation,
			Sequence: record.Sequence + 1}
		if _, err := store.Workers().Persist(context.WithoutCancel(ctx), at, workers.OpFinish, json.RawMessage(`{}`)); err != nil {
			log.Warn().Str("session", session).Err(err).Msg("Failed to finish execution for turn without stream")
		}
	}
	return stream, nil
}

// endExecution flushes the turn's stream and marks its execution finished, adopting a live epoch on stale-epoch errors.
func endExecution(ctx context.Context, store sessions.Store, stream *workers.Stream) (bool, error) {
	finishing := false
	err := stream.Flush(ctx)
	if err == nil {
		finishing, err = true, workers.Finish(ctx, stream)
	}
	if err != nil && errors.Is(err, fault.ErrStaleEpoch) {
		if epoch, failure := ledgerEpoch(ctx, store); failure == nil {
			if _, err = stream.Adopt(ctx, epoch); err == nil && !finishing {
				finishing, err = true, workers.Finish(ctx, stream)
			}
		}
	}
	if endRefused(ctx, store, stream, finishing, err) {
		return true, nil
	}
	return finishing, err
}

// endRefused terminates a stream after a permanently refused or conflicting pending write so the execution does not block future turns.
func endRefused(ctx context.Context, store sessions.Store, stream *workers.Stream, finishing bool, err error) bool {
	if finishing || err == nil || errors.Is(err, fault.ErrStaleEpoch) || errors.Is(err, workers.ErrPendingReceipt) {
		return false
	}
	if _, refused := fault.Refused(err); !refused && !errors.Is(err, fault.ErrConflict) {
		return false
	}
	if _, ended := store.Workers().Persist(ctx, stream.At(), workers.OpFinish, json.RawMessage(`{}`)); ended != nil {
		log.Debug().Str("execution", stream.At().Execution).Err(ended).Msg("Failed to finish execution after permanent write refusal")
		return false
	}
	return true
}

// finishTurn asynchronously flushes and finishes an unclaimed turn execution, storing retry work if it fails.
func (a *Agent) finishTurn(r *run, stream *workers.Stream) {
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		finishing, err := endExecution(ctx, store, stream)
		if err == nil {
			return
		}
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to finish turn execution in session store")
		r.mu.Lock()
		r.unfinished = func(ctx context.Context) error {
			_, err := stream.Retry(ctx)
			if err == nil && !finishing {
				err = workers.Finish(ctx, stream)
			}
			a.followStream(r, stream)
			return err
		}
		r.mu.Unlock()
	})
}

// followStream moves the run to the continuation session if the stream's writes created a continuation.
func (a *Agent) followStream(r *run, stream *workers.Stream) {
	if stream == nil || stream.At().Session == stream.Origin() || stream.At().Session == r.sessionID() {
		return
	}
	store, err := a.store()
	if err != nil {
		return
	}
	ctx, id := context.WithoutCancel(a.ctx), r.sessionID()
	target, err := store.ResumeTarget(ctx, id)
	if err == nil && target != "" && target != id {
		err = a.moveOnto(ctx, r, target)
	}
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to move session to continuation")
	}
}

// endLeft finishes any pending execution left by the previous root turn before the next one starts.
func (a *Agent) endLeft(ctx context.Context, r *run) {
	r.mu.Lock()
	left := r.unfinished
	r.unfinished = nil
	r.mu.Unlock()
	if left == nil {
		return
	}
	if err := left(context.WithoutCancel(ctx)); err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to finish earlier turn execution in session store")
	}
}

// blocking reports whether err is a ledger refusal due to an active turn or cut-short turn.
func blocking(err error) bool {
	refusal, ok := fault.Refused(err)
	return ok && (refusal.Reason == fault.ReasonUnknownExecution || refusal.Reason == fault.ReasonSessionBusy)
}

// cutShort reports whether err is a ledger refusal due to a cut-short turn.
func cutShort(err error) bool {
	refusal, ok := fault.Refused(err)
	return ok && refusal.Reason == fault.ReasonUnknownExecution
}

// waitsBehindCut reports whether a turn failed to start because cut-short turns block the queue.
func waitsBehindCut(err error) bool {
	_, ok := errors.AsType[*behindCut](err)
	return ok
}

// dropFront cancels an orphaned queued admission at the front of the queue if no local state tracks it.
func (a *Agent) dropFront(ctx context.Context, store sessions.Store, r *run, session string) bool {
	pending, err := store.Ledger().List(ctx, session, true)
	if err != nil {
		return false
	}
	at := slices.IndexFunc(pending, func(row authority.Admission) bool { return row.Status == authority.AdmissionQueued })
	if at < 0 || a.waitsFor(r, keyOf(pending[at])) {
		return false
	}
	front := pending[at].ID
	_, err = fenced(ctx, store, func(epoch authority.Epoch) (authority.Admission, error) {
		return store.Ledger().Cancel(ctx, epoch, front)
	})
	if err != nil {
		log.Debug().Str("session", session).Str("admission", front).Err(err).Msg("Failed to cancel orphaned queued admission")
		return false
	}
	return true
}

// waitsFor reports whether key is tracked by the run's ledger tracking, queue, steering, resumed turn, or parked messages.
func (a *Agent) waitsFor(r *run, key string) bool {
	if row, _ := r.ledger.known(key); row != "" {
		return true
	}
	r.mu.Lock()
	held := r.life.resumed == key || slices.ContainsFunc(r.queue, func(q queued) bool { return q.admission == key }) ||
		slices.ContainsFunc(r.steering, func(s *steer) bool { return s.admission == key })
	r.mu.Unlock()
	if held {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.ContainsFunc(a.left[r.sessionID()], func(q queued) bool { return q.admission == key })
}

// unstarted returns an unstarted turn's admission: marks reclaimed turns unknown, preserves queued rows on shutdown, and cancels others.
func (a *Agent) unstarted(r *run, admission string) {
	if admission == "" {
		return
	}
	c := r.takeReclaimed(admission)
	switch {
	case c == nil && a.ctx.Err() != nil:
		r.ledger.forget(admission)
		return
	case c == nil:
		a.settleAdmission(r, admission)
		return
	}
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		defer r.ledger.forget(c.key)
		if _, err := store.Ledger().MarkUnknown(ctx, c.fence, c.admission, nil); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to mark interrupted turn unknown")
		}
	})
}

// failedTurnNotice is appended when a failed turn did not execute any tools.
const failedTurnNotice = "Your request was not processed. Send it again if you still want it carried out."

// settleTurn finishes the turn's execution and settles its ledger admission as completed, interrupted, failed, or unknown on shutdown or
// settlement failure.
func (a *Agent) settleTurn(r *run, c *turnClaim, outcome string) {
	if c == nil {
		return
	}
	closing := a.ctx.Err() != nil
	settled := outcomeOf(outcome)
	reply := ""
	r.mu.Lock()
	if settled == authority.OutcomeCompleted {
		reply = r.final
	}
	// Automated turns record their trigger source.
	automated, kept := r.started != "", c.kept
	r.mu.Unlock()
	// Capture turn results before advancing the run.
	result, session := resultOf(reply, settled, kept.turn, r), r.sessionID()
	kept.into(result)
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		defer r.ledger.forget(c.key)
		admissions := store.Ledger()
		transfers := c.passed()
		if outcome == turnStopped && closing {
			if _, err := admissions.MarkUnknown(ctx, c.fence, c.admission, transfers); err != nil {
				log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to mark stopped turn unknown on shutdown")
			}
			return
		}
		if c.stream != nil {
			if _, err := endExecution(ctx, store, c.stream); err != nil {
				log.Debug().Str("session", r.sessionID()).Err(err).Msg("Failed to finish turn execution before settlement")
			}
		}
		landed(ctx, store, session, result, kept.turn)
		var boundary *authority.TurnBoundary
		if outcome == turnFailed {
			boundary = boundaryOf(ctx, store, r.sessionID(), c.mark, automated)
		}
		if _, err := admissions.Settle(ctx, c.fence, c.admission, settled, result, transfers, boundary); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to settle turn in session store")
			if _, err := admissions.MarkUnknown(ctx, c.fence, c.admission, transfers); err != nil {
				log.Debug().Str("session", r.sessionID()).Err(err).Msg("Failed to mark turn unknown after settlement failure")
			}
		}
	})
}

// outcomeOf maps a turn outcome string to an authority.AdmissionOutcome.
func outcomeOf(outcome string) authority.AdmissionOutcome {
	switch outcome {
	case turnComplete:
		return authority.OutcomeCompleted
	case turnStopped:
		return authority.OutcomeInterrupted
	}
	return authority.OutcomeFailed
}

// unsavedError is used when a persistence-failed turn is missing error text.
const unsavedError = "The session store could not be written. Check its health with /doctor, then send your message again."

// resultOf builds the settled admission result map for a turn.
func resultOf(reply string, outcome authority.AdmissionOutcome, th *turning, r *run) map[string]any {
	failed := outcome == authority.OutcomeFailed
	value := map[string]any{"final_response": memory.Unfenced(reply), "messages": []any{}, "completed": outcome == authority.OutcomeCompleted,
		"failed": failed, "interrupted": outcome == authority.OutcomeInterrupted, "session_id": r.sessionID()}
	r.mu.Lock()
	turn, row, exit := r.turnID, r.turnRow, r.turnExit
	asked, served := r.modelsAsked()
	prompt := r.spent.prompt
	var address string
	if r.sent != nil {
		address = r.sent.route.Shown()
	}
	// Unread user steering left for the next turn.
	pending := r.leftover()
	// Message that interrupted this turn on arrival.
	interrupting := ""
	if outcome == authority.OutcomeInterrupted && r.halt == hooks.StopInterrupted {
		for _, q := range slices.Backward(r.queue) {
			if q.mine() {
				interrupting = cmp.Or(q.display, q.text)
				break
			}
		}
	}
	r.mu.Unlock()
	// Turns hitting their step budget are not marked completed.
	if exit == agentfailure.ExitBudget || strings.HasPrefix(exit, agentfailure.ExitSteps) {
		value["completed"] = false
	}
	// Output-truncated or call-dropped turns leave a partial result.
	if strings.HasPrefix(exit, agentfailure.ExitTruncated) || strings.HasPrefix(exit, agentfailure.ExitCallDropped) {
		value["completed"], value["partial"] = false, true
	}
	if turn != "" && row > 0 {
		value["turn_id"], value["user_row"] = turn, row
	}
	if pending != "" {
		value["pending_steer"] = pending
	}
	if interrupting != "" {
		value["interrupt_message"] = interrupting
	}
	if exit != "" {
		value["turn_exit_reason"] = exit
	}
	if asked != "" {
		value["requested_model"] = asked
		value["served_model"] = nil
		if served != "" {
			value["served_model"] = served
		}
	}
	if address != "" {
		value["base_url"] = address
	}
	value["last_prompt_tokens"] = prompt
	if th != nil {
		value["api_calls"], value["model"], value["provider"] = th.calls, th.model, th.provider
		value["response_reused"] = th.reused && reply != ""
		maps.Copy(value, th.tally.export())
	}
	return map[string]any{"result": value, "usage": map[string]any{}}
}

// into merges turnKept fields (hook transforms, guardrails, failure reason, and error) into the settled result.
func (k turnKept) into(result map[string]any) {
	value, _ := result["result"].(map[string]any)
	if value == nil {
		return
	}
	value["response_transformed"] = k.transformed
	value["pre_transform_response"] = nil
	if k.original != "" {
		value["pre_transform_response"] = memory.Unfenced(k.original)
	}
	if k.guardrail != nil {
		value["guardrail"] = k.guardrail
	}
	if k.reason != "" {
		value["failure_reason"], value["failure_retryable"] = k.reason, k.retryable
	}
	if value["failed"] != true {
		return
	}
	final := ""
	if k.turn != nil {
		final = memory.Unfenced(k.turn.final)
	}
	if words := cmp.Or(k.failure, final); words != "" {
		value["error"] = words
	}
	if value["turn_exit_reason"] == agentfailure.ExitPersistence {
		value["error"] = cmp.Or(k.failure, final, unsavedError)
		value["failure_reason"] = agentfailure.ExitPersistence + ":" + string(cmp.Or(k.cause, fault.CauseUnknown))
	}
}

// landed populates latest turn reasoning and session usage metrics in the settled result if the store is readable.
func landed(ctx context.Context, store sessions.Store, session string, result map[string]any, th *turning) {
	value, _ := result["result"].(map[string]any)
	if value == nil {
		return
	}
	if th != nil {
		if messages, err := store.Messages(ctx, session, sessions.Model); err == nil {
			if reasoning := turnReasoning(messages, th.row); reasoning != "" {
				value["last_reasoning"] = reasoning
			}
		}
	}
	record, err := store.Get(ctx, session)
	if err != nil {
		return
	}
	used := record.GetUsage()
	prompt := used.GetInput() + used.GetCacheRead() + used.GetCacheWrite()
	maps.Copy(value, map[string]any{"input_tokens": used.GetInput(), "output_tokens": used.GetOutput(), "cache_read_tokens": used.GetCacheRead(),
		"cache_write_tokens": used.GetCacheWrite(), "reasoning_tokens": used.GetReasoning(), "prompt_tokens": prompt,
		"completion_tokens": used.GetOutput(), "total_tokens": prompt + used.GetOutput(), "estimated_cost_usd": used.GetEstimatedCost(),
		"cost_status": cmp.Or(used.GetCostStatus(), "unknown"), "cost_source": cmp.Or(used.GetCostSource(), "none")})
}

// turnReasoning returns the latest assistant reasoning text for the turn after user message row, or after the last user message.
func turnReasoning(messages []*sessionsv1.Message, row int64) string {
	reasoning := ""
	for _, m := range messages {
		switch {
		case row > 0 && m.GetId() <= row:
			continue
		case contexts.RealUser(m):
			if row > 0 {
				return reasoning
			}
			reasoning = ""
		case m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && strings.TrimSpace(m.GetReasoning()) != "":
			reasoning = m.GetReasoning()
		}
	}
	return reasoning
}

// boundaryOf returns the TurnBoundary closing an open failed turn on the transcript, or nil if already closed or empty.
func boundaryOf(ctx context.Context, store sessions.Store, session string, mark int64, automated bool) *authority.TurnBoundary {
	boundary := &authority.TurnBoundary{ReplaceAfter: &mark}
	if automated {
		boundary.Notice = agentfailure.Automated
	}
	messages, err := store.Messages(ctx, session, sessions.Model)
	if err != nil {
		return boundary
	}
	at := len(messages) - 1
	for at >= 0 && !conversed(messages[at]) {
		at--
	}
	if at < 0 {
		return nil
	}
	called := func(m *sessionsv1.Message) bool {
		return m.GetRole() == sessionsv1.Role_ROLE_TOOL || m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(m.GetToolCalls()) > 0
	}
	if last := messages[at]; last.GetRole() != sessionsv1.Role_ROLE_USER && !called(last) {
		return nil
	}
	if !slices.ContainsFunc(messages, func(m *sessionsv1.Message) bool { return m.GetId() > mark && called(m) }) {
		boundary.Notice = failedTurnNotice
	}
	return boundary
}

// conversed reports whether m is a user, assistant, or tool message.
func conversed(m *sessionsv1.Message) bool {
	switch m.GetRole() {
	case sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_TOOL:
		return true
	}
	return false
}

// supersede resolves earlier cut-short turns superseded by a completed turn.
func (a *Agent) supersede(r *run, c *turnClaim) {
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		session := r.sessionID()
		cut, err := cutOff(ctx, store, session)
		if err != nil {
			return
		}
		for _, row := range cut {
			if c != nil && row.Seq >= c.seq {
				continue
			}
			_, err := fenced(ctx, store, func(epoch authority.Epoch) (authority.Admission, error) {
				return store.Ledger().ResolveUnknown(ctx, epoch, row.ID, row.Generation, "", nil)
			})
			if err != nil {
				log.Debug().Str("session", session).Err(err).Msg("Failed to supersede earlier cut-short turn")
			}
		}
	})
}

// outcome maps a context and error to a turn outcome string.
func outcome(ctx context.Context, err error) string {
	return outcomeAs(ctx.Err() != nil, err)
}

// outcomeAs maps a cancellation flag and error to a turn outcome string.
func outcomeAs(stopped bool, err error) string {
	switch {
	case stopped:
		return turnStopped
	case err != nil && safetyRefusal(err):
		return turnRefused
	case err != nil:
		return turnFailed
	}
	return turnComplete
}
