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

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/memory"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// fits refuses a session that is too long to run again because opening it would show more messages than the resume limit in the settings.
// The count is what a resume loads: each message the session and its earlier segments show once, not only the rows of the session the
// last compression left, so a conversation compressed many times is held to the same limit as one never compressed. A limit of 0 turns the
// check off. A count above the limit fails with *sessions.ResumeTooLarge.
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

// How a turn ended, which outcome returns and its settlement in the admission ledger follows
const (
	turnComplete = "complete"
	turnStopped  = "stopped"
	turnFailed   = "error"
	// turnRefused is a turn that ended on a safety refusal of the provider, which already took the turn out of what the model reads
	turnRefused = "refused"
)

// turnClaim is the row of the admission ledger a turn runs under: the key the run knows its input by, the row, the fence that the turn's
// settlement presents, the highest message id when the turn was claimed, the row's place in the ledger's order, and what the run that sent
// the input asks of its turn, nil for nothing. stream is the receipt stream of the execution the claim reserved for the turn, nil for a
// turn cut short that resume took again, whose execution Reclaim reserved with a secret no process holds, and for a turn whose stream the
// store could not open.
type turnClaim struct {
	key, admission string
	fence          authority.Fence
	mark, seq      int64
	wants          *wants
	stream         *workers.Stream
	// Who wrote the input of a turn cut short that resume took again, as its row keeps them, zero for a person at a window
	author tools.Author
	// passing guards transfers, which the steps of the turn write as they deliver steers and the settlement of the claim reads
	passing sync.Mutex
	// transfers holds the rows of the inputs of users' steers that passSteers passed to the claim, each with whether an agent of the turn
	// read its text. The settlement of the claim decides each with it: steered once the turn completed, interrupted otherwise, and queued
	// again at its place when its text was never read
	transfers map[string]bool
	// What the turn leaves for its settlement to keep in its result, written while the turn runs and as it ends. r.mu held
	kept turnKept
}

// What a turn leaves for the settlement of its claim to keep in its result, beside what the run holds
type turnKept struct {
	// The hooks' view of the turn, nil for a turn that never began, such as a compaction alone
	turn *turning
	// What the session store said went wrong of a turn whose write it failed, unknown for any other turn
	cause fault.Cause
	// The transform_llm_output hooks rewrote the reply, and the reply as they were handed it, empty for a held turn, whose reply leaves
	// only as they made it
	transformed bool
	original    string
	// The verdict of the guardrails that stopped the turn, nil when none did
	guardrail map[string]any
	// Why the turn failed or ended short and whether sending its message again may work, as its watchers and whatever waited for it hear,
	// and the words a failed turn ended with, masked. Empty for a turn that ended well or was stopped
	reason    string
	retryable bool
	failure   string
}

// guardrailOf returns the verdict of the guardrails that stopped a turn as the turn's result keeps it: what they did, why, their words, the
// tool and how often it repeated, and the hash of the call's arguments, never the arguments themselves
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

// claimAnswer is the answer of a claim: the row it started with the scope of the execution reserved for it, or whether the front of the
// queue moved away from the row it named.
type claimAnswer struct {
	claimed *authority.ClaimedAdmission
	moved   bool
	scope   workers.Scope
}

// turnEntry is what the next turn of a run starts with, which work takes from the message the turn runs: the kind of execution the turn
// runs as, empty for compute, and the member check of the room the message is admitted behind, nil for a message no room sent.
type turnEntry struct {
	kind   workers.Kind
	hosted authority.MemberGuard
}

// claimTries caps the claims one turn makes while it withdraws inputs nothing here holds from the front of the session queue, or while
// a refusal for work cut short names nothing that /continue or /discard resolves.
const claimTries = 4

// behindCut is the refusal of a claim whose input waits in the session queue for the turns cut short in the conversation, which /continue
// or /discard resolves. It carries the refusal in the words the session speaks.
type behindCut struct{ error }

func (b *behindCut) Unwrap() error { return b.error }

// enter takes the session for one turn: one turn at a time for the session in this process, a place under the limit on sessions working at
// once, and the start of the turn as an execution before its first write. A root turn of an admitted input claims its row in the admission
// ledger and reserves its execution in one write, which moves the turn generation of the session; any other root turn moves the generation
// and registers its execution in one write. Either way the turn's receipt stream opens on the execution, so a late write of an earlier
// turn is refused. A subagent's turn runs as the child execution its parent reserved. The function it returns gives everything back with
// the outcome: it ends the turn's execution and settles the claim with it.
func (a *Agent) enter(ctx context.Context, r *run, admission string) (func(outcome string), error) {
	a.mu.Lock()
	// A subagent's turn runs inside its parent's turn, which already holds a place under the limit
	if limit := a.config.GetInt(sessionsconfig.MaxConcurrent); limit > 0 && len(a.life.turns) >= limit && r.child == nil {
		count := len(a.life.turns)
		a.mu.Unlock()
		a.unstarted(r, admission)
		return nil, fmt.Errorf("icebath is replying in %s, which is its limit.", strs.Count(count, "session"))
	}
	id := r.sessionID()
	a.life.turns[id] = time.Now()
	a.mu.Unlock()
	leave := func() {
		a.mu.Lock()
		delete(a.life.turns, id)
		delete(a.life.turns, r.sessionID())
		a.mu.Unlock()
	}
	// When the session's earlier run was released while its turn ran, that turn ends before this turn begins
	open, err := a.life.gates.enter(ctx, id)
	if err != nil {
		leave()
		a.unstarted(r, admission)
		return nil, err
	}
	r.mu.Lock()
	in, root := r.entering, r.child == nil
	r.entering = turnEntry{}
	r.mu.Unlock()
	// The execution of the session's last root turn ends before this turn starts, when its end did not land as that turn ended
	var lease *turnLease
	if root {
		a.endLeft(ctx, r)
		// One process at a time runs a turn of the conversation: a root turn takes its lease first, and gives its input back without it
		if lease, err = a.leaseTurn(ctx, r); err != nil {
			open()
			leave()
			a.unstarted(r, admission)
			return nil, err
		}
	}
	// The turn's input is claimed before the turn writes anything, so a turn the ledger refuses never runs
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
		// A root turn without a claim runs as an execution of its own
		if stream, err = a.startTurn(ctx, r, in.kind); err != nil {
			lease.release()
			open()
			leave()
			return nil, err
		}
	}
	// A claimed turn's execution runs on the session the conversation of its input routes to now, which a summary another turn made may
	// have moved past the run's session, so the run moves onto it before the turn writes, and the turn writes through its stream there
	if stream != nil && stream.At().Session != r.sessionID() {
		if err := a.moveOnto(ctx, r, stream.At().Session); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not move the turn onto the session its conversation goes on in")
		}
	}
	lease.keep(r)
	r.mu.Lock()
	r.claimed, r.stream, r.lease = c, stream, lease
	r.mu.Unlock()
	if stream != nil {
		// Background units the turn dispatches write their ledger rows through the turn's execution while it lives
		a.async.executing(r, stream)
	}
	// A root turn that makes no progress for as long as the settings allow is stopped by the liveness watchdog, which lets its lease go
	unwatch := a.watchTurn(r, lease, root)
	return func(outcome string) {
		unwatch()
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
			// Units still running write their rows through the ledger's owner verbs once the turn's execution ends. The hand-over ends
			// before every end of the stream: its finish, its settlement and the cut of a turn icebath stopped, which leaves it unfinished
			a.async.executing(r, nil)
		}
		// A turn that returned no error but ended on an exit that fails it, such as one stopped on a pending tool result, ended failed
		r.mu.Lock()
		exit := r.turnExit
		r.mu.Unlock()
		if verdict, ok := agentfailure.ExitOf(exit); ok && verdict.Fails && outcome == turnComplete {
			outcome = turnFailed
		}
		a.settleTurn(r, c, outcome)
		r.mu.Lock()
		r.turnID, r.turnRow, r.turnExit = "", 0, ""
		r.mu.Unlock()
		if c == nil && stream != nil {
			a.finishTurn(r, stream)
		}
		// A turn that ended well supersedes the turns cut short before it, which nothing picks up any more
		if outcome == turnComplete {
			a.supersede(r, c)
		}
		// The gate opens once the settlement and the end of the turn's execution are written, so the session's next turn starts after
		// them, in this run or in the session's next run, and a released session is given up only after them. The context never ends, so
		// the wait ends once the writes are made
		if c != nil || stream != nil {
			_ = r.ledger.settled(context.WithoutCancel(a.ctx))
		}
		// The conversation goes on in the continuation a publication of the turn made, also one that landed with the end of its execution
		a.followStream(r, stream)
		// The conversation's lease goes once the turn's writes are made, so a turn of another process starts after them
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

// takeReclaimed returns the claim resume made for the turn cut short with the key, and nil for any other input. The claim leaves the run,
// so one turn settles it.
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

// claimTurn claims the row of the turn's input in the admission ledger, after every admission write the run asked before the turn: the
// row moves to started under a new generation of the session and the epoch of this process, and the claim it returns is what the turn
// settles. A turn cut short that resume took again is claimed already. A turn with no input, or with an input the store could not record,
// runs without a claim. An input the ledger refused ends its turn with that refusal in the words its session speaks before the turn
// begins. An input whose claim the ledger refuses because turns cut short in the conversation hold the queue, which /continue or /discard
// resolves, ends its turn with a *behindCut, and its row stays queued for work to keep it waiting. A refusal for work cut short that names
// no such turn, from a resolution that landed after the claim or from other work of the conversation, is claimed again and then ends the
// turn with the refusal, as one because another turn runs does, and work gives the input back. An input the ledger holds behind another
// input the run keeps waiting, such as a message moved ahead in the queue or a run's message that goes while the user's messages are
// held, runs out of the ledger's order without a claim, and leaves the queue as it starts, so a restart never sends it twice. A turn
// stopped before its claim gives its input back and ends with the stop.
//
// The claim and the reservation of the turn's execution of the kind in, which runs under the epoch of this process, are one write, and
// the turn's receipt stream opens on that execution. An input a room member sent behind a member check (in.hosted) is looked at by that
// check before the claim: a member the room no longer lets answer withdraws the input and ends its turn with the refusal before the turn
// starts, and a failure of the check gives the input back and ends the turn with the failure. Such an input queued behind a row a process
// that ended left, the input of a try the room no longer runs, takes the queue's front once dropFront withdraws that row.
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
		// The store could not record the input, so its turn runs as one the store keeps no record of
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
	// The execution of the turn proves itself with the claim of its scope, for the sender of the input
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
				log.Warn().Str("session", session).Err(err).Msg("Could not claim the turn of a message in the session store")
				break
			}
			// The input stays queued, behind the turns cut short that the listing of /continue and /discard names. A store that can't list
			// them keeps it waiting too, for the wait reads the listing again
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
		// The front of the queue is another input: one nothing here holds leaves the queue, and the claim is tried again behind it
		if !got.moved || !a.dropFront(ctx, store, r, session) {
			break
		}
	}
	// The input leaves the queue as its turn starts, also when the turn was stopped meanwhile
	cancelRow(context.WithoutCancel(ctx), store, session, row)
	r.ledger.forget(admission)
	return nil, nil
}

// lookAtMember runs the member check of the room an input is admitted behind, before the claim of its turn: the rooms store opens, and
// the check for GuardExecute runs and lets the rooms writer go at once. The writers are never held across the claim, because the session
// writer comes before the rooms writer (ruling 3.3). A member the room no longer lets answer withdraws the input's row from the session
// queue and ends its turn with the refusal in the words its session speaks. Any other failure of the check is returned as it is.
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

// How a root turn keeps the lease on its conversation: refreshed every minute, each refresh waiting for the store twenty seconds at most
// and never past two seconds before the lease's deadline, and a release the store refused tried again every second
const (
	leaseRefresh         = time.Minute
	leaseRefreshPatience = 20 * time.Second
	leaseExpiryMargin    = 2 * time.Second
	leaseReleaseRetry    = time.Second
)

// What a turn says of the lease on its conversation that another process holds
const (
	leaseWaitNote  = "Another icebath is running a turn of this conversation, so this turn waits for it to finish."
	leaseLostNote  = "Another icebath took over this conversation, so this turn stopped. Send your message again to continue here."
	leaseStaleNote = "The session store could not renew this conversation's lease in time, so this turn stopped to keep the conversation " +
		"whole. Send your message again to continue."
)

// errLeaseWait ends a turn that waited for the lease on its conversation as long as a turn waits for it.
var errLeaseWait = errors.New("Another icebath ran a turn of this conversation for longer than this turn could wait, so this turn did not " +
	"start. Send it again once that turn finishes.")

// turnLease is the lease a root turn holds on its conversation in the session store, which no turn of another process takes while it
// lasts: the session and the holder it was taken for, the deadline of its committed expiry, which only a refresh that held moves, and
// whether its turn still runs, which its refresher stops only while it does. A nil lease is one the turn runs without, because the
// store could not be reached; each of its methods does nothing.
type turnLease struct {
	a       *Agent
	store   sessions.Store
	session string
	holder  string
	done    chan struct{}
	once    sync.Once
	// deadline and active are read and written with mu held
	mu       sync.Mutex
	deadline time.Time
	active   bool
}

// leaseTurn takes the lease on the conversation of the session for one root turn, waiting while a turn of another process holds it and
// telling the windows that the turn waits. A turn that waited as long as it may, a store that refused the lease and a turn stopped
// meanwhile end before the turn starts. A store that can't be reached leaves the turn to run without a lease.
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
		r.waiting(fmt.Sprintf("⏳ Still waiting for the other turn of this conversation to finish, %s so far.", strs.About(so)))
	}
	// A store busy with another writer is no holder and shows nothing, but that writer may have been the last write of the turn before
	wait.OnContended = func() { waited = true }
	// The expiry the lease gets is stamped after this time, so a deadline counted from it is never later than the committed one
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
		log.Warn().Str("session", l.session).Err(err).Msg("Could not take the turn lease of the conversation in the session store")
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
	// The turn that held the conversation may have summarized it into a continuation while this one waited, so the run moves onto where
	// the conversation goes on before the turn writes, the way a resume finds it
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

// keep refreshes the lease while its turn runs, in the background where Close waits for it.
func (l *turnLease) keep(r *run) {
	if l != nil {
		l.a.aside(func() { l.refresh(r) })
	}
}

// refresh renews the lease every leaseRefresh until it is released or icebath closes. A refresh that held moves the deadline to the lease
// lifetime from a time taken before it. A refresh that failed keeps the lease until its deadline. A lease another holder took, or one
// whose deadline came without a refresh that held, stops the turn while it still runs, because another process may run the
// conversation now.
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
		// A turn the liveness watchdog stopped renews its lease no more, so one that can't unwind lets the conversation go once it expires
		if !active {
			return
		}
		// A lease the store could not renew before its deadline stops the turn as a lease another holder took does, with words of its own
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
				log.Debug().Str("session", l.session).Err(err).Msg("Could not refresh the turn lease of the conversation")
				continue
			}
		}
		l.mu.Lock()
		if l.active {
			log.Error().Str("session", l.session).Msg("The turn lease of the conversation was lost while its turn ran, so the turn stopped")
			r.mu.Lock()
			a.notify(r, note)
			r.halts(hooks.StopLeaseLost)
			r.mu.Unlock()
		}
		l.mu.Unlock()
		return
	}
}

// abandon stops renewing the lease of a turn the liveness watchdog stopped, without giving it back: a turn that can't unwind keeps the
// conversation only until the lease expires, and the release at the end of enter still gives it back once the turn does end.
func (l *turnLease) abandon() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.active = false
	l.mu.Unlock()
}

// release gives the lease back once and ends its refresher. A release the store refused is tried again every leaseReleaseRetry until it
// lands or the lease's deadline passes, in the background where Close waits for it, because a turn of the conversation in another process
// waits until then. The takeover of this process deletes a lease its release never reached.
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
				log.Debug().Str("session", l.session).Err(err).Msg("Could not release the turn lease of the conversation")
			}
		})
	})
}

// identity returns the process id and the start time in seconds of this process, which the claim of an execution it runs binds.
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

// openStream opens the receipt stream of a turn's execution, which the turn's writes go through, with the claim a subagent of the turn is
// reserved under: the profile of the session, this process, the principal, and the delegation limits of the session's settings. It
// returns nil when the store can't open the stream, and the turn then runs without one. The caller holds none of the run's locks.
func (a *Agent) openStream(ctx context.Context, store sessions.Store, r *run, opening workers.Opening,
	principal authority.Principal) *workers.Stream {
	settings := a.settings(r)
	pid, birth := a.identity()
	opening.Process = a.sessions.Key()
	opening.Claim = workers.ChildClaim{Profile: r.profileName(), PID: pid, Birth: birth, Principal: principal,
		Children: max(maxChildren(settings), 1), Depth: maxSpawnDepth(settings)}
	stream, err := workers.NewStream(ctx, store.Workers(), opening)
	if err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not open the receipt stream of a turn")
		return nil
	}
	return stream
}

// startTurn starts a root turn that holds no claim as an execution of the kind, compute when empty: one write moves the turn generation
// of the session and registers the execution turn:<session>:<16 hex> with a secret only this turn holds, and the turn's receipt stream
// opens on it. Work of the conversation cut short does not hold such a turn back. A refusal of the store, such as another turn of the
// conversation that runs, ends the turn before it starts in the words its session speaks. A store that can't be reached or can't open
// the stream leaves the turn to run without an execution, as a turn the store keeps no record of, and an execution registered without a
// stream ends at once.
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
		log.Warn().Str("session", session).Err(err).Msg("Could not start the execution of a turn in the session store")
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
			log.Warn().Str("session", session).Err(err).Msg("Could not end the execution of a turn that runs without its stream")
		}
	}
	return stream, nil
}

// endExecution ends the execution of a root turn: every write of its stream lands, then execution.finish makes it terminal. A write
// refused under an epoch this process no longer holds, as after a restore of the store, moves the execution to the live epoch of this
// process and goes again there. A write the store refused for good ends the execution all the same (endRefused). It returns whether the
// write left pending is the finish itself, and why the end did not land.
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

// endRefused ends the execution of a stream whose pending write the store refused for good, a refusal or a conflict that left nothing
// written, with execution.finish at the place that write left free. The refusal stands on the stream, so sending the write again only
// meets it again, and the execution would hold the session from the next turn, as upstream's owner revokes the worker whose write it
// refused. It reports whether the finish landed. A refused finish, a stale epoch and a failure whose outcome is unknown end nothing
func endRefused(ctx context.Context, store sessions.Store, stream *workers.Stream, finishing bool, err error) bool {
	if finishing || err == nil || errors.Is(err, fault.ErrStaleEpoch) || errors.Is(err, workers.ErrPendingReceipt) {
		return false
	}
	if _, refused := fault.Refused(err); !refused && !errors.Is(err, fault.ErrConflict) {
		return false
	}
	if _, ended := store.Workers().Persist(ctx, stream.At(), workers.OpFinish, json.RawMessage(`{}`)); ended != nil {
		log.Debug().Str("execution", stream.At().Execution).Err(ended).Msg("Could not end an execution whose write the store refused")
		return false
	}
	return true
}

// finishTurn ends the execution of a root turn that held no claim once the turn is over, after the run's earlier admission writes. An end
// that does not land is kept, and the session's next root turn makes it before it starts (endLeft), so the execution never holds the
// session after its turn.
func (a *Agent) finishTurn(r *run, stream *workers.Stream) {
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		finishing, err := endExecution(ctx, store, stream)
		if err == nil {
			return
		}
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not end the execution of a turn in the session store")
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

// followStream moves the run onto the session its conversation goes on in once a publication of the stream made a continuation the run
// is not on: one that landed as the end of the execution sent it again after the turn, or one whose move failed in the turn. A stream
// that published nothing, and a run already on the session the stream writes, move nothing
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
		log.Warn().Str("session", id).Err(err).Msg("Could not move the session onto the continuation its summary made")
	}
}

// endLeft makes the end of the execution of the session's last root turn that did not land when that turn ended, once, before the next
// root turn starts. An end that fails again is logged, and the takeover of this process ends that execution.
func (a *Agent) endLeft(ctx context.Context, r *run) {
	r.mu.Lock()
	left := r.unfinished
	r.unfinished = nil
	r.mu.Unlock()
	if left == nil {
		return
	}
	if err := left(context.WithoutCancel(ctx)); err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not end the execution of an earlier turn in the session store")
	}
}

// blocking reports whether the ledger refused a claim because another turn of the session runs or work of the conversation was cut short.
func blocking(err error) bool {
	refusal, ok := fault.Refused(err)
	return ok && (refusal.Reason == fault.ReasonUnknownExecution || refusal.Reason == fault.ReasonSessionBusy)
}

// cutShort reports whether the ledger refused a claim because work of the conversation was cut short and waits to be resolved.
func cutShort(err error) bool {
	refusal, ok := fault.Refused(err)
	return ok && refusal.Reason == fault.ReasonUnknownExecution
}

// waitsBehindCut reports whether a turn ended before it began because turns cut short in the conversation hold the session's queue, so
// its input waits in the queue until /continue or /discard resolves them.
func waitsBehindCut(err error) bool {
	_, ok := errors.AsType[*behindCut](err)
	return ok
}

// dropFront withdraws the input at the front of the session queue when nothing here holds it: no message the run keeps waiting, no
// guidance for the running reply, no turn cut short that resumes and no message kept for the session's next run. Such a row was left by a
// message whose withdrawal the store refused, and nothing would ever run it. It reports whether it withdrew one.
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
		log.Debug().Str("session", session).Str("admission", front).Err(err).Msg("Could not withdraw an input nothing runs")
		return false
	}
	return true
}

// waitsFor reports whether the run or the session's next run still holds the input with the key: an input the run admitted and did not
// let go of yet, which covers a message its sender admitted and puts on the queue right after, a message in the queue, guidance for the
// running reply, the turn cut short that runs next, or a message kept for the session's next run. The caller holds none of the locks.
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

// unstarted gives back the input of a turn that did not begin: a turn cut short that resume took again is cut short again, so /continue
// picks it up later, an input whose turn icebath stopped as it closed stays queued in the ledger, so the next icebath sends it, and any
// other input leaves the queue. An empty key gives back nothing.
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
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not mark an interrupted turn cut short again")
		}
	})
}

// failedTurnNotice closes a failed turn that ran no tool, so the person reads that nothing of it was carried out.
const failedTurnNotice = "Your request was not processed. Send it again if you still want it carried out."

// settleTurn settles the turn's row in the admission ledger once the turn ended, after the run's earlier admission writes: completed with
// its reply, interrupted when someone stopped it, and failed when it failed, with a failed-turn boundary that closes the transcript the
// failure left open. A turn that ended on a safety refusal settles failed with no boundary, because the refusal already took the turn out
// of what the model reads. A turn icebath stopped mid-run while it closed is cut short instead, so the process that runs the session next
// picks it up the way it picks up a turn a stopped process left. A settlement the store refuses cuts the turn short too, which /continue
// or /discard then resolves. A turn without a claim settles nothing. The execution the claim reserved ends before the settlement, as the
// worker of a turn finishes before its owner settles it; a turn icebath stopped mid-run keeps its execution for the cut, and the
// settlement ends the executions of the turn that did not end.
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
	// Every turn icebath started itself carries what started it, notices included
	automated, kept := r.started != "", c.kept
	r.mu.Unlock()
	// The result is read off the run as the turn ended, before the run goes on, and what the store holds of the turn once its writes landed
	result, session := resultOf(reply, settled, kept.turn, r), r.sessionID()
	kept.into(result)
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		defer r.ledger.forget(c.key)
		admissions := store.Ledger()
		transfers := c.passed()
		if outcome == turnStopped && closing {
			if _, err := admissions.MarkUnknown(ctx, c.fence, c.admission, transfers); err != nil {
				log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not keep the turn icebath stopped for the next icebath")
			}
			return
		}
		if c.stream != nil {
			if _, err := endExecution(ctx, store, c.stream); err != nil {
				log.Debug().Str("session", r.sessionID()).Err(err).Msg("Could not end the execution of a turn before its settlement")
			}
		}
		landed(ctx, store, session, result, kept.turn)
		var boundary *authority.TurnBoundary
		if outcome == turnFailed {
			boundary = boundaryOf(ctx, store, r.sessionID(), c.mark, automated)
		}
		if _, err := admissions.Settle(ctx, c.fence, c.admission, settled, result, transfers, boundary); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not settle the turn in the session store")
			if _, err := admissions.MarkUnknown(ctx, c.fence, c.admission, transfers); err != nil {
				log.Debug().Str("session", r.sessionID()).Err(err).Msg("Could not mark the turn cut short after its settlement failed")
			}
		}
	})
}

// outcomeOf returns the outcome of the admission ledger for how a turn ended.
func outcomeOf(outcome string) authority.AdmissionOutcome {
	switch outcome {
	case turnComplete:
		return authority.OutcomeCompleted
	case turnStopped:
		return authority.OutcomeInterrupted
	}
	return authority.OutcomeFailed
}

// The error a turn that failed to write the session keeps when it has no reply of its own to keep
const unsavedError = "The session store could not be written. Check its health with /doctor, then send your message again."

// resultOf returns the result a settled turn keeps in the admission ledger, in the shape every reader of a stored result takes: its reply
// without the recalled memory it repeats, whether it completed, failed or was stopped, why it ended, the model calls it made, the model
// and provider it ran on last with the address the settings write and the model asked and served, the tokens of the newest prompt, the
// session, whether the reply repeats text already shown, the tool calls it attempted and refused, and the person's guidance it left
// unread. Why it failed and its error are kept by turnKept.into. The turn's id with the row of its user message when it stored one: a turn that stored no user message names neither, so a host that addresses the turn by its row
// refuses to. th is nil for a turn that never began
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
	// The person's guidance the turn left unread, which the work loop sends on as the next message once the turn settled (steer.go)
	pending := r.leftover()
	// The message whose arrival stopped the turn, which waits in the queue as the next one (upstream interrupt_message)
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
	// A turn at its step limit did not complete, whatever it answered there
	if exit == agentfailure.ExitBudget || strings.HasPrefix(exit, agentfailure.ExitSteps) {
		value["completed"] = false
	}
	// A reply cut at its output limit that could not be continued leaves the turn unfinished, with what came (upstream partial_result)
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

// into puts what the turn left for its settlement into the result resultOf made: whether the hooks rewrote the reply and the reply they
// were handed, the guardrails' verdict that stopped the turn, why the turn failed or ended short and whether sending again may work as
// every other reader of its end hears it, the words a failed turn ended with as its error, and for a turn that failed to write the session
// the reason with what the store said went wrong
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

// landed puts into the result what the store holds of the turn once its writes landed: the newest reasoning a reply of the turn carries,
// and the tokens and cost the session took so far. A store that can't be read leaves them out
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

// The newest reasoning a reply of the turn whose user message is the row carries, after that row and before the next message of a person,
// empty when none carries any. A turn that stored no user message reads from the end of the transcript back to the last person's message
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

// boundaryOf returns the boundary that closes a failed turn on the session's transcript, and nil when the transcript ends closed already,
// with a reply or a boundary, or holds no message of the conversation. The transcript ends where the ledger reads its end: at its last
// message from the user, the assistant or a tool, past the system rows the model reads. A turn that ran a tool or asked for one, above the
// mark of its claim, gets the ledger's hedged words, because some of its actions may have run, and any other turn the words that say
// nothing of it was done. A transcript the store can't read gets the hedged boundary, which is true of every turn. A turn icebath started
// itself, such as a scheduled run or a background result, says in place of the hedged words that nobody sent it and it is not run again.
// The boundary replaces one written above the mark rather than adding a second.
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

// conversed reports whether the message is part of the conversation the ledger closes: one from the user, the assistant or a tool.
func conversed(m *sessionsv1.Message) bool {
	switch m.GetRole() {
	case sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_TOOL:
		return true
	}
	return false
}

// supersede resolves the session's turns that were cut short before the turn that just ended well, because that turn went past them and
// nothing picks them up any more. A turn without a claim goes past every turn cut short in the session. A transcript that ends closed gets
// no boundary for them.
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
				log.Debug().Str("session", session).Err(err).Msg("Could not settle a turn a later one went past")
			}
		}
	})
}

// outcome returns how a turn ended, for settling its admission: stopped, refused for safety, failed or complete.
func outcome(ctx context.Context, err error) string {
	return outcomeAs(ctx.Err() != nil, err)
}

// outcomeAs returns how a turn ended as outcome does, from whether something stopped it as the caller read it once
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
