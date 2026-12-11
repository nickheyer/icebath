package server

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
)

// crashStack caps the stack trace one recovered panic writes to the log.
const crashStack = 64 << 10

// crashed writes a recovered panic and its stack to the profile's error log, where /logs reads it with secrets masked, and returns the
// error the interrupted step ends with. profile and session may be empty for work that belongs to no session.
func crashed(profile, session, doing string, p any) *agentfailure.Crash {
	stack := debug.Stack()
	if len(stack) > crashStack {
		stack = stack[:crashStack]
	}
	event := log.Error()
	if profile != "" {
		event = event.Str("profile", profile)
	}
	if session != "" {
		event = event.Str("session", session)
	}
	event.Str("doing", doing).Str("panic", fmt.Sprint(p)).Bytes("stack", stack).Msg("Recovered a panic; only the step that hit it failed")
	return &agentfailure.Crash{Doing: doing, Value: p}
}

// caught runs fn and turns a panic inside it into a *agentfailure.Crash error, so a broken plugin or step fails on its own instead of
// taking icebath and every other session down.
func caught[T any](profile, session, doing string, fn func() (T, error)) (out T, err error) {
	defer func() {
		if p := recover(); p != nil {
			var zero T
			out, err = zero, crashed(profile, session, doing, p)
		}
	}()
	return fn()
}

// guarded runs fn, the body of one reply or summary of r, on the turn goroutine. A panic anywhere in it ends that job as failed with
// a *agentfailure.Crash, which the turn loop settles, records and tells like any other failure, and icebath keeps running. The locks
// the panicking step left held are released first, so the loop can go on. The profile is read before fn runs, while r.mu is free.
func (a *Agent) guarded(r *run, doing string, fn func() error) (err error) {
	profile := r.profileName()
	defer func() {
		if p := recover(); p != nil {
			a.unwound(r)
			err = crashed(profile, r.sessionID(), doing, p)
		}
	}()
	return fn()
}

// heldTurn is what one pass of the reply loop holds while it runs a job, so rescued can let go of it when the loop itself panics.
type heldTurn struct {
	// took is set once the pass has taken its job, so a restarted loop always makes progress.
	took bool
	// admission is the job's admission until the turn is entered; enter and finish settle it from then on.
	admission string
	// stop cancels the job's context.
	stop context.CancelFunc
	// finish settles the entered turn and lets go of its claim, lease, gate and concurrency slot.
	finish func(outcome string)
	// ticket is the runner job waiting for this turn to end.
	ticket *ticket
}

// rescued is deferred at the top of the reply loop. A panic in the loop's own bookkeeping, outside the guarded reply, is written to the
// log, the locks it left held are released, the job it interrupted is settled as failed and every claim, lease and gate it held is let
// go, the session and any runner job waiting on the turn are told, and the run goes idle. A loop that had taken a job starts again for
// the work still queued, so a deterministic panic fails each job once and never spins.
func (a *Agent) rescued(r *run, profile string, held *heldTurn) {
	p := recover()
	if p == nil {
		return
	}
	a.unwound(r)
	crash := crashed(profile, r.sessionID(), "running the reply loop", p)
	if held.stop != nil {
		held.stop()
	}
	// Each step runs under its own recover: a second panic here would end the process.
	if finish := held.finish; finish != nil {
		held.finish = nil
		a.settledAfter(r, profile, func() { finish(turnFailed) })
	} else if held.admission != "" {
		a.settledAfter(r, profile, func() { a.unstarted(r, held.admission) })
	}
	a.settledAfter(r, profile, func() { a.unwant(r) })
	told := agentlaunch.Failed + crash.Error() + " Send your message again to continue."
	r.mu.Lock()
	defer r.mu.Unlock()
	r.text.Reset()
	r.reasoning.Reset()
	r.muted = false
	a.notify(r, told)
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Failure{Failure: &agentv1.Failure{Layer: agentfailure.LayerGateway,
		Code: string(agentfailure.Crashed), Retryable: true, Message: crash.Error()}}})
	if !r.failed {
		r.failed = true
		if r.stir != nil {
			r.stir()
		}
	}
	held.ticket.end(turnEnd{err: errors.New(told)})
	r.markBusy(false)
	r.wait = ""
	r.started, r.asker, r.viewer, r.quiet = "", approvals.Asker{}, false, false
	r.unattended.Store(false)
	r.publish(busyEvent(false))
	if !held.took || !r.runnable() {
		return
	}
	if err := a.start(r); err != nil {
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Could not restart the reply loop after a panic")
	}
}

// settledAfter runs one cleanup step of rescued under its own recover.
func (a *Agent) settledAfter(r *run, profile string, step func()) {
	defer a.sparedFor(r, profile, "letting go of a turn after a panic")
	step()
}

// written runs one queued store write of r's session under its own recover: a panic fails that write alone, so the writes queued
// behind it still run and whoever waits for the ledger to settle is still woken.
func (a *Agent) written(r *run, write func(ctx context.Context, store sessions.Store), store sessions.Store) {
	defer a.sparedFor(r, r.profileName(), "writing a session record")
	write(context.WithoutCancel(a.ctx), store)
}

// changedSpared tells r's watchers that its settings changed, from a goroutine or timer of its own. A panic there releases the locks
// it left held and is written to the log instead of ending the process.
func (a *Agent) changedSpared(r *run) {
	defer a.sparedFor(r, "", "telling a session's watchers its settings changed")
	a.changed(r)
}

// spared is deferred by background work of the agent that belongs to no session. A panic there is written to the log instead of
// ending the process.
func spared(doing string) {
	if p := recover(); p != nil {
		crashed("", "", doing, p)
	}
}

// sparedFor is deferred by a goroutine that works for r's session, with the session's profile read when the goroutine starts. A panic
// there releases the locks it left held and is written to the log instead of ending the process.
func (a *Agent) sparedFor(r *run, profile, doing string) {
	if p := recover(); p != nil {
		a.unwound(r)
		crashed(profile, r.sessionID(), doing, p)
	}
}

// shielded runs one tool call like dispatch. The tool's own handler already turns its panics into error results; this covers the
// rest of the call (hooks, guards, approval and result handling), so a panic there fails that call alone and the turn carries on.
func (x *executor) shielded(ctx context.Context, p *pending, env tools.Env, waits *waiting) (result ran) {
	profile := ""
	if env.Config != nil {
		profile = env.Config.Profile()
	}
	defer func() {
		if failure := recover(); failure != nil {
			x.a.unwound(x.r)
			err := crashed(profile, x.r.sessionID(), "running the tool "+toolName(p), failure)
			result = ran{text: fmt.Sprintf("Error executing tool '%s': %s", toolName(p), tools.SanitizeToolError(err.Error())), failed: true,
				effect: "unknown"}
		}
	}()
	return x.dispatch(ctx, p, env, waits)
}

// unwound releases the locks that a step which panicked on this goroutine left held. Go unwinds a panicking step without running an
// Unlock that was not deferred, and a lock left that way would stop every later step of the session, or of every session for the
// agent's own lock. memlock records which goroutine holds each lock, so a lock still recorded for this goroutine after the recover was
// taken by the frames that unwound. Must run on the goroutine that recovered the panic, before anything takes r.mu.
func (a *Agent) unwound(r *run) {
	held := memlock.Held()
	if len(held) == 0 {
		return
	}
	var restore []*memlock.Lock
	for _, own := range []struct {
		name string
		lock *memlock.Lock
	}{{"run", &r.mu}, {"agent", &a.mu}, {"ongoing", &a.ongoing.mu}, {"listings", &a.listings.mu}} {
		before := locksNamed(held, own.name)
		if before == 0 || !own.lock.Locked() {
			continue
		}
		own.lock.Unlock()
		held = memlock.Held()
		// The lock this goroutine holds is another one of the same name when the count did not drop: the released one belongs to a step
		// running elsewhere, which gets it back below.
		if locksNamed(held, own.name) == before {
			restore = append(restore, own.lock)
		}
	}
	for _, lock := range restore {
		lock.Lock()
	}
	if len(held) > 0 {
		log.Error().Str("session", r.sessionID()).Strs("held", held).
			Msg("A recovered panic left locks held that icebath could not release, so the session may stop responding")
	}
}

// locksNamed counts the lock sections in held that belong to locks called name.
func locksNamed(held []string, name string) int {
	count := 0
	for _, section := range held {
		if strings.HasPrefix(section, name+" ") {
			count++
		}
	}
	return count
}

// preparedSafely runs a tool's pre-approval step. A panic in it counts as no pre-approval, so the call asks at run time as usual.
func preparedSafely(ctx context.Context, def tools.Def, call *tools.Call) (tools.Prepared, bool) {
	type got struct {
		prepared tools.Prepared
		ok       bool
	}
	profile := ""
	if call.Env != nil && call.Env.Config != nil {
		profile = call.Env.Config.Profile()
	}
	out, err := caught(profile, call.SessionID, "preparing the tool "+def.Name, func() (got, error) {
		prepared, ok := def.Prepare(ctx, call)
		return got{prepared, ok}, nil
	})
	if err != nil {
		return tools.Prepared{}, false
	}
	return out.prepared, out.ok
}

// compressedSafely runs a context engine's summary. A panic in the engine fails that attempt with a *agentfailure.Crash, which the
// summary path reports like any failed summary.
func compressedSafely(ctx context.Context, engine contexts.Engine, env *contexts.Env, request *contexts.Request) (*contexts.Result, error) {
	profile := ""
	if env != nil && env.Config != nil {
		profile = env.Config.Profile()
	}
	session := ""
	if env != nil {
		session = env.Session
	}
	return caught(profile, session, "summarizing the session", func() (*contexts.Result, error) {
		return engine.Compress(ctx, env, request)
	})
}
