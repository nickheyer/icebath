package server

import (
	"context"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	hooksconfig "github.com/lotekrelay/icebath/v2/internal/hooks/config"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// A client that attaches to a local session it was not attached to opens it: the on_session_open hook fires once per open, never for
// a reconnect or for another stream of a client already attached. The open is registered before the attach returns and delivered
// off the caller's path, so the client never waits on a plugin. The session's next turn waits for it within a bound, so plugins see
// the open before the model does. The delivery first makes a removed worktree of the session again where it was.

const (
	// openWait bounds how long a turn waits for an open delivery when the hook callback timeout is shorter or off.
	openWait = 5 * time.Second
	// openReconnect is how soon a client attaching again after it detached counts as a reconnect when the session keeps no
	// reconnection grace of its own.
	openReconnect = 30 * time.Second
	// openLeftKept caps how many detached clients a run remembers for telling a reconnect from an open.
	openLeftKept = 64
)

// sessionOpenings tracks the open deliveries of one run: at most one runs, and opens that arrive meanwhile join one more delivery
// after it, so a hung callback holds one goroutine however often the session is opened.
type sessionOpenings struct {
	mu sync.Mutex
	// When each client last detached, so an attach within the reconnection grace is a reconnect.
	left map[string]time.Time
	// busy is closed once no delivery runs or waits, and nil while none does.
	busy chan struct{}
	// again is set when an open arrived while a delivery ran, so one more delivery follows it.
	again bool
	// joined is set once an open joined a waiting delivery, so the warning is logged once.
	joined bool
	// limit is the hook callback timeout the running delivery read, which extends a turn's wait.
	limit time.Duration
}

// open registers an open by client at now and reports whether a delivery must start for it. A client that detached within grace is
// reconnecting, which is no open.
func (o *sessionOpenings) open(client string, grace time.Duration, now time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	at, back := o.left[client]
	delete(o.left, client)
	if back && now.Sub(at) < grace {
		return false
	}
	if o.busy == nil {
		o.busy, o.again, o.joined = make(chan struct{}), false, false
		return true
	}
	if o.again && !o.joined {
		o.joined = true
		log.Warn().Str("client", client).
			Msg("An earlier on_session_open delivery is still running, so the opens meanwhile fire once, after it")
	}
	o.again = true
	return false
}

// next reports whether another delivery follows the one that just ended, and marks the run settled when none does.
func (o *sessionOpenings) next() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.again {
		o.again = false
		return true
	}
	if o.busy != nil {
		close(o.busy)
		o.busy = nil
	}
	return false
}

// leave records that client detached at now.
func (o *sessionOpenings) leave(client string, now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.left == nil {
		o.left = map[string]time.Time{}
	}
	if len(o.left) >= openLeftKept {
		oldest, first := "", time.Time{}
		for name, at := range o.left {
			if oldest == "" || at.Before(first) {
				oldest, first = name, at
			}
		}
		delete(o.left, oldest)
	}
	o.left[client] = now
}

// waiting returns the channel that closes once no open delivery runs or waits, nil when none does, and the callback timeout the
// running delivery read.
func (o *sessionOpenings) waiting() (chan struct{}, time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.busy, o.limit
}

// openedBy registers an open of r by client, unless it reconnects, and starts delivering it when no delivery runs. An open starts
// nothing when the profile has no on_session_open callback and no worktree host could make a removed tree of the session again.
// Requires r.mu: the delivery runs on its own goroutine.
func (a *Agent) openedBy(r *run, client string) {
	hooked := a.hooks != nil && a.hooks.Has(a.config.In(r.profile), hooks.SessionOpen)
	if !hooked && a.worktrees == nil {
		return
	}
	grace := a.config.GetDuration(sessionsconfig.KeptAfterWindow)
	if grace <= 0 {
		grace = openReconnect
	}
	if !r.openings.open(client, grace, time.Now()) {
		return
	}
	if !a.aside(func() { a.deliverOpens(r) }) {
		r.openings.next()
	}
}

// deliverOpens fires on_session_open for r until no open waits behind the delivery that ran.
func (a *Agent) deliverOpens(r *run) {
	defer func() {
		for r.openings.next() {
		}
	}()
	for {
		a.fireOpen(r)
		if !r.openings.next() {
			return
		}
	}
}

// fireOpen fires on_session_open for r's session when it is local, with "create" while it has no messages and "resume" after. A
// session that ignores the profile's settings loads no plugin, so nothing fires. A removed worktree of the session is made again first.
func (a *Agent) fireOpen(r *run) {
	// A client that opens a session whose worktree was removed finds it made again where it was, before any reply (workspace.go).
	a.rebuildDir(a.ctx, r)
	if a.hooks == nil || !a.hooks.Has(a.config.In(r.profileName()), hooks.SessionOpen) || r.ignoresSettings() {
		return
	}
	store, err := a.store()
	if err != nil {
		return
	}
	session, err := store.Get(a.ctx, r.sessionID())
	if err != nil || !tools.Local(surfaceOf(session)) {
		return
	}
	settings := a.settings(r)
	r.openings.mu.Lock()
	r.openings.limit = settings.GetDuration(hooksconfig.CallbackTimeout)
	r.openings.mu.Unlock()
	reason := "resume"
	if session.GetMessages() == 0 {
		reason = "create"
	}
	a.hooks.Fire(a.ctx, settings, hooks.SessionOpened{Session: session.GetId(), Platform: platformOf(session), Reason: reason})
}

// openSettled waits for an open delivery of r still pending or running, before a turn runs. The wait lasts openWait, extended to the
// hook callback timeout once the delivery read a longer one: a hung callback delays the turn and never wedges it, and its delivery
// keeps running.
func (a *Agent) openSettled(ctx context.Context, r *run) {
	busy, _ := r.openings.waiting()
	if busy == nil {
		return
	}
	first := time.NewTimer(openWait)
	defer first.Stop()
	select {
	case <-busy:
		return
	case <-ctx.Done():
		return
	case <-first.C:
	}
	if _, limit := r.openings.waiting(); limit > openWait {
		rest := time.NewTimer(limit - openWait)
		defer rest.Stop()
		select {
		case <-busy:
			return
		case <-ctx.Done():
			return
		case <-rest.C:
		}
	}
	log.Warn().Str("session", r.sessionID()).Msg("The on_session_open hook is still running, so the turn goes ahead without waiting for it")
}
