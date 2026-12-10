package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// finalClosed and finalShutdown are the reasons that on_session_finalize hooks receive when this process releases a session without ending
// it, and when it releases a session during shutdown.
const (
	finalClosed   = "closed"
	finalShutdown = "shutdown"
)

// Windows reports to the agent which windows reach this server and when a window goes away.
type Windows interface {
	// Live reports whether the window with the id still reaches the server
	Live(id string) bool
	// OnGone calls fn for each window once that window is gone
	OnGone(fn func(id string))
}

// Attended gives the agent the windows that reach its server, so that a session held by a window that went away passes to the next window
// that writes to the session.
func (a *Agent) Attended(windows *server.Windows) {
	if windows == nil {
		return
	}
	a.mu.Lock()
	a.life.windows = windows
	a.mu.Unlock()
	windows.OnGone(a.windowGone)
}

// agentLife is the state the agent keeps for its sessions besides their runs: the turns running now, one turn at a time for each session,
// and the windows that reach its server.
type agentLife struct {
	turns map[string]time.Time
	// When the low disk question was last put to a window
	advised time.Time
	// Allows one turn at a time for each session id in this process, even when the turns belong to different runs
	gates turnGates
	// Windows that reach the server. nil until Attended sets them
	windows Windows
	// Reports whether an act on the profile folder is active. While such an act runs, the agent does not take a session in that profile.
	// nil until Halting sets it
	halted func(profile string) bool
	// Taking a session and giving it up in the store, one at a time for each session id
	owning keyedLocks
	// Counts the sessions being taken now, by profile. StopProfile waits until the count for its profile drops to zero. Under the agent's
	// lock
	taking map[string]int
	// adopted maps each profile to the sentence reporting that the search for the first provider with credentials added a provider to the
	// profile while a window without a session read the new session settings. The sentence is shown in the profile's next new session
	adopted map[string]string
	// Subagent sessions with a task that holds their run. The mark is set before the run is made and cleared when the task releases the run,
	// so the run is never released to make room or after a grace period in between. Under the agent's lock
	subagents map[string]bool
	// remains has, by session, the details each run released without its session ending left of itself, until the session's next run here
	// takes them back (revive) or the session is deleted. Under the agent's lock
	remains map[string]runRemains
}

// subagentOf marks the session as a subagent session with a task that holds its run, or clears the mark when held is false.
func (a *Agent) subagentOf(session string, held bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if held {
		a.life.subagents[session] = true
		return
	}
	delete(a.life.subagents, session)
}

// Halting gives the agent the test that reports whether an act is moving or removing a profile now, so the agent does not take a session in
// that profile meanwhile.
func (a *Agent) Halting(halted func(profile string) bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.life.halted = halted
}

// newAgentLife returns an agentLife with every map made.
func newAgentLife() *agentLife {
	return &agentLife{turns: map[string]time.Time{}, adopted: map[string]string{}, subagents: map[string]bool{}, taking: map[string]int{},
		remains: map[string]runRemains{}}
}

// runLife is what a session keeps besides its turn: the windows watching it, when it last did anything, and the timer that releases it once
// no window watches it.
type runLife struct {
	clients map[string]int
	active  time.Time
	closing *time.Timer
	// Route stored in the session record, in the recordKey form. Empty when the route is unknown
	route string
	// resumed is the admission for a turn cut short that runs again as the next turn. resuming is the admission being picked up, from the
	// moment the pickup starts until its turn ends, so the same admission is never picked up twice
	resumed, resuming string
	// Model title to write once the turn ends, when it would share the turn's own local server
	title func()
	// Whether the session keeps the messages that the store refused in a separate file. The session got a notice about that file
	diverted bool
	// gone is the window that held the session until that window went away. It holds the session again when it comes back and watches
	// it, unless another window took the session in the meantime. It is empty when no window went away
	gone string
	// reclaiming says that a look at the session's owner in the store is running (reclaim)
	reclaiming bool
	// left is the window that stopped watching the session last, and leftAt is when it stopped (rejoining)
	left   string
	leftAt time.Time
}

// runRemains is what a run released for want of use leaves of itself that the session's record does not keep, which the session's next
// run here takes back (revive): whether its last turn failed, what its model calls took, and the window that held it.
type runRemains struct {
	failed bool
	spent  spent
	holder string
}

// processKey returns the key for this process among the processes that share the settings folder, or an empty string when this process
// has no key.
func (a *Agent) processKey() string {
	return a.sessions.Key()
}

// take returns the run for the session in the record just read, taken for this process, and whether the run was made now: the run this
// process has already, otherwise a new run after the session is owned in the store. A session run by another live process is refused with
// *sessions.Elsewhere, and a dead owner's session is taken over with the messages that waited for its turns. A new run starts with the
// notices that the session's earlier runs stored, and with the details that its earlier run here left when it was released (revive).
func (a *Agent) take(store sessions.Store, session *sessionsv1.Session) (*run, bool, error) {
	id := session.GetId()
	a.mu.Lock()
	r := a.runs[id]
	closing := a.ctx.Err() != nil
	_, released := a.life.remains[id]
	a.mu.Unlock()
	switch {
	case r != nil:
		return r, false, nil
	case closing:
		return nil, false, connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
	}
	// A session that ran here until it was released for want of use comes back regardless of its length, because the reopen limit is for
	// sessions opened again, not for one this process ran all along
	if err := a.fits(session); err != nil && !released {
		return nil, false, err
	}
	// The taking is counted before the profile is tested, so an act on the profile either refuses it here or waits for it in StopProfile
	profile := session.GetProfile()
	a.mu.Lock()
	halted := a.life.halted
	a.life.taking[profile]++
	a.mu.Unlock()
	defer a.taken(profile)
	if halted != nil && halted(profile) {
		return nil, false, connect.NewError(connect.CodeFailedPrecondition, "The profile "+profile+" is being renamed or "+
			"deleted. Try again in a moment.")
	}
	// Taking the session never interleaves with giving up the session's earlier run, which would give up the new run's session
	unlock := sync.OnceFunc(a.life.owning.lock(id))
	defer unlock()
	if r := a.here(id); r != nil {
		return r, false, nil
	}
	if err := store.Own(a.ctx, id); err != nil {
		if errors.Is(err, sessions.ErrNoProcess) {
			return nil, false, connect.NewError(connect.CodeFailedPrecondition, "This icebath could not register itself as a running "+
				"process, so it can't run sessions. Check that the settings folder is writable.")
		}
		return nil, false, err
	}
	// The record is read again once the session is owned, and the session's settings are fixed when it first runs
	if read, err := store.Get(a.ctx, id); err == nil {
		session = read
	}
	fixed, said, err := a.fix(a.ctx, store, session)
	switch {
	case err != nil:
		log.Warn().Str("session", id).Err(err).Msg("The session's own settings could not be fixed as it first ran")
	case fixed != nil:
		session = fixed
	}
	var shown int64
	if _, last, _, err := store.TranscriptMark(a.ctx, id); err == nil {
		shown = last
	}
	// The notices that the session's earlier runs stored are read before the run is registered, so a notice it gives itself is never read
	// twice
	notices := noticesOf(a.ctx, store, id)
	a.mu.Lock()
	r = a.runs[id]
	made := r == nil
	if made {
		// A session that runs again can end again, and its finalize hooks run for that end too
		delete(a.ended, id)
		r = &run{profile: session.GetProfile(), watchers: map[chan *agentv1.WatchResponse]*backlog{},
			life: runLife{active: time.Now(), route: recordedRoute(session)}, oneshot: session.GetSource() == oneshotSource,
			delegated: session.GetRelation() == sessions.RelationSubagent,
			client:    storedClient(session), overrides: sessions.OverridesOf(session), skills: storedSkills(session), shown: shown, stir: a.stir,
			surface: surfaceOf(session), title: session.GetTitle(), notices: notices, known: session}
		r.mu.Named("run")
		// A session whose pick was stored as a chosen route or a client's model lock, and whose own settings name no model, resumes on
		// that pick, so the model that a fallback served last never becomes its model
		if model, route, ok := storedPick(session); ok {
			r.model = model
			if route.Provider != nil {
				r.provider = *route.Provider
			}
		}
		r.session.Store(&id)
		// The details that the session's earlier run here left when it was released come back with the new run
		a.revive(r, id)
		// The agent hears at the next turn about checkpoints restored in the session folder since the session last did anything
		r.restored = time.Now()
		if updated := session.GetUpdated(); updated != nil {
			r.restored = updated.AsTime()
		}
		// The session uses the accounts in its record, including accounts that another process put it on before this process took it over
		r.seat = a.seatOf(store, session, r.sessionID)
		a.runs[id] = r
	}
	a.mu.Unlock()
	// The run is registered, so a release of the session's earlier run sees the new run and keeps the session
	unlock()
	if !made {
		return r, false, nil
	}
	// An act on the profile that began while the run was made may have stopped the profile's runs before this run was among them, so the
	// run is released here
	if halted != nil && halted(session.GetProfile()) {
		a.close(r, "")
		return nil, false, connect.NewError(connect.CodeFailedPrecondition, "The profile "+session.GetProfile()+" is being renamed or "+
			"deleted. Try again in a moment.")
	}
	// A title that a user gives a running session elsewhere, such as in the sessions list, reaches its windows, and a session with lapsed
	// ownership is taken back
	a.titling.Do(func() {
		a.aside(a.followTitles)
		a.aside(a.followOwners)
	})
	a.approvals.Watch(id, func() {
		event := approvalsEvent(a.approvals.Pending(id))
		r.mu.Lock()
		defer r.mu.Unlock()
		r.publish(event)
	})
	// A goal parked on something that runs on its own is watched again, so the agent continues once that work is over
	if g := goalOf(session); g != nil && g.Status == agentconfig.GoalActive && g.parked() {
		a.watchGoal(r)
	}
	if a.approvals.Restore(id, session.GetYolo()) {
		a.tell(r, "⚠ "+approvals.SkipKept())
	}
	if said != "" {
		a.tell(r, "✓ "+said)
	}
	// The messages that the user sent before this process last released the session wait in its queue again, admissions that a gone process
	// left are taken up, and a model picked for one reply that a restart cut short gives way to the model the session had before
	a.pickUp(a.ctx, store, r)
	a.aside(func() { a.async.pending(r) })
	a.adoptWaits(r.profileName(), id)
	a.uncut(a.ctx, r)
	a.stir()
	a.evict(r)
	return r, true, nil
}

// taken marks one session taking in the profile as finished.
func (a *Agent) taken(profile string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.life.taking[profile]--; a.life.taking[profile] <= 0 {
		delete(a.life.taking, profile)
	}
}

// recheckOwners asks for a look at the owner that the store has for each running session (followOwners). It returns immediately and
// never blocks, because the store asks for it after a write.
func (a *Agent) recheckOwners() {
	select {
	case a.rechecks <- struct{}{}:
	default:
	}
}

// followOwners looks at the owner that the store has for each running session each time a look is asked for (recheckOwners), until
// icebath closes. The store asks for one after this process takes a session or releases one, and after it refuses a write that this
// process made to a session it runs, which is how this process learns that its ownership lapsed. Nothing is renewed on a schedule.
func (a *Agent) followOwners() {
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-a.rechecks:
		}
		runs := a.held()
		if len(runs) == 0 {
			continue
		}
		store, err := a.store()
		if err != nil {
			continue
		}
		ids := make([]string, len(runs))
		for i, r := range runs {
			ids[i] = r.sessionID()
		}
		read, err := store.Sessions(a.ctx, ids)
		if err != nil {
			continue
		}
		records := map[string]*sessionsv1.Session{}
		for _, session := range read {
			records[session.GetId()] = session
		}
		for _, r := range runs {
			if session := records[r.sessionID()]; session != nil && lapsed(session) {
				a.reclaim(r)
			}
		}
	}
}

// reclaim takes the run's session back for this process, in the background, once its record no longer has this process as its owner
// while this process still runs it. That happens when another process judged this one dead during a pause, such as a stop in a
// debugger or a lock file deleted by hand while this process slept, and released its sessions. So ownership never lapses for a process that
// is alive (I4). A session that another live process took over in the meantime belongs to that process: the run here is released, and
// its windows show the session that the other process runs. A look that already runs for the run covers this one.
func (a *Agent) reclaim(r *run) {
	r.mu.Lock()
	busy := r.life.reclaiming
	r.life.reclaiming = true
	r.mu.Unlock()
	if busy {
		return
	}
	done := func() {
		r.mu.Lock()
		r.life.reclaiming = false
		r.mu.Unlock()
	}
	look := func() {
		defer done()
		id := r.sessionID()
		store, err := a.store()
		if err != nil {
			return
		}
		// The taking back never interleaves with a release of the run, so a session this process just released is never owned again
		unlock := a.life.owning.lock(id)
		if a.here(id) != r {
			unlock()
			return
		}
		err = store.Own(a.ctx, id)
		unlock()
		var elsewhere *sessions.Elsewhere
		switch {
		case err == nil:
			log.Info().Str("session", id).Msg("A running session's ownership was restored after another process released it")
			a.stir()
		case errors.As(err, &elsewhere):
			log.Warn().Str("session", id).Str("owner", elsewhere.Owner.Key).
				Msg("A running session was released here because another process took it over")
			a.close(r, "")
		case !errors.Is(err, sessions.ErrNotFound):
			log.Warn().Str("session", id).Err(err).Msg("A running session's ownership could not be restored")
		}
	}
	if !a.aside(look) {
		done()
	}
}

// runOf returns the run for the session in the record just read, and takes the session for this process like take.
func (a *Agent) runOf(store sessions.Store, session *sessionsv1.Session) (*run, error) {
	r, _, err := a.take(store, session)
	return r, err
}

// gate returns the run for the session that a window's request writes. Without a run here, the session is owned when the store allows it,
// and the asking window holds the new run. When the asking window holds the run, the request continues. When the server itself holds it,
// this process's own connection continues, and another process's window takes a session that a window left behind, made in the app or on
// the command line. Any other request is refused. When another window holds the run, a window that went away passes it to the asking
// window, and a live window keeps it.
func (a *Agent) gate(ctx context.Context, profile, id string) (*run, error) {
	session, err := a.inScope(ctx, profile, id)
	if err != nil {
		return nil, err
	}
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	window := server.WindowID(ctx)
	own := server.Own(ctx)
	r, made, err := a.take(store, session)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case made && (window != "" || own):
		if r.holder == "" && window != "" && leftBehind(r.surface) && !r.delegated {
			r.holder = window
		}
	case made:
		return nil, connect.NewError(connect.CodeFailedPrecondition, "This session belongs to another terminal. Clone it to continue here.")
	case r.holder == window && (window != "" || own):
	case r.holder == "" && r.life.gone == window && window != "":
	case r.holder == "" && r.life.gone == "" && own && leftBehind(r.surface):
		return r, nil
	case r.holder == "":
		return nil, connect.NewError(connect.CodeFailedPrecondition, "The server runs this session for "+r.surface+". Clone it to continue here.")
	default:
		return nil, connect.NewError(connect.CodeFailedPrecondition, "This session is open in another terminal. Clone it to continue here.")
	}
	if r.holder != window {
		r.holder, r.life.gone = window, ""
		a.stir()
	}
	return r, nil
}

// HeldBy returns the window that holds the session in this process, for example the window that asks the user for a sudo password for the
// session's commands. It returns an empty string when this process has no run for the session or the server itself holds the session.
func (a *Agent) HeldBy(session string) string {
	if r := a.here(session); r != nil {
		return r.heldBy()
	}
	return ""
}

// surfaceOf returns the surface that has the session now, which is the surface that made the session when no other surface took it up
// since.
func surfaceOf(session *sessionsv1.Session) string {
	return sessions.Surface(session)
}

// leftBehind reports whether a session on the surface is a session that a window left behind, which means the app or the command line has
// the session.
func leftBehind(surface string) bool {
	switch surface {
	case "tui", "cli", "":
		return true
	}
	return false
}

// windowLive reports whether the window with the id still reaches this server. A window unknown to this process counts as live.
func (a *Agent) windowLive(id string) bool {
	a.mu.Lock()
	windows := a.life.windows
	a.mu.Unlock()
	return windows == nil || windows.Live(id)
}

// writable refuses a write to the session from the request's window through another service the way gate refuses it, without taking the
// session. Writes to a session that this process does not run are left to the owner check in the store.
func (a *Agent) writable(ctx context.Context, id string) error {
	r := a.here(id)
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case a.mayWrite(r, server.WindowID(ctx), server.Own(ctx)):
		return nil
	case r.holder == "":
		return connect.NewError(connect.CodeFailedPrecondition, "The server runs this session for "+r.surface+". Clone it to change it here.")
	}
	return connect.NewError(connect.CodeFailedPrecondition, "This session is open in another window. Clone it to change it here.")
}

// mayWrite reports whether the request's window may write the run's session the way gate allows it. The caller holds r.mu.
func (a *Agent) mayWrite(r *run, window string, own bool) bool {
	if r.holder != "" {
		return r.holder == window && (window != "" || own)
	}
	if r.life.gone != "" {
		return r.life.gone == window && window != ""
	}
	if r.child != nil {
		return own
	}
	return own && leftBehind(r.surface)
}

// windowGone passes the runs that the window held to the next window that writes them, once the window stopped reaching the server for
// longer than any reconnecting window takes (server.Windows). An unwatched run is released after the window close delay. The window that
// comes back and watches one of these sessions, before another window took it, holds it again (attach, revive).
func (a *Agent) windowGone(id string) {
	for _, r := range a.held() {
		r.mu.Lock()
		gone := r.holder == id
		if gone {
			r.holder, r.life.gone = "", id
			if len(r.life.clients) == 0 && !r.busy {
				a.park(r, a.config.GetDuration(sessionsconfig.KeptAfterWindow))
			}
		}
		r.mu.Unlock()
		if gone {
			a.changed(r)
		}
	}
	a.stir()
}

// evict releases sessions while the running count is over the live limit, in order of their last activity, earliest first: only a session
// that nothing keeps here (closeIdle), and never the run given, which was just taken for whoever asked. A session shown in a connected
// terminal's window, held by a live window, waiting on its user, or with work that outlives its turns is never released to make room (I1).
func (a *Agent) evict(taken *run) {
	limit := a.config.GetInt(sessionsconfig.MaxLive)
	if limit <= 0 {
		return
	}
	// A run lock is never taken under the agent lock, because a starting turn takes the agent lock under its run lock
	held := a.held()
	over := len(held) - limit
	// The sessions other icebaths that share these settings run count toward the limit too
	if store, err := a.store(); err == nil {
		if elsewhere, err := store.OwnedElsewhere(a.ctx, "", false); err == nil {
			over += elsewhere
		}
	}
	if over <= 0 {
		return
	}
	type candidate struct {
		r      *run
		active time.Time
	}
	var idle []candidate
	for _, r := range held {
		if r == taken {
			continue
		}
		asking := len(a.approvals.Pending(r.sessionID())) > 0
		r.mu.Lock()
		holder := r.holder
		free := len(r.life.clients) == 0 && !r.busy && !asking && !r.waitsOnUser() && !a.rejoining(r)
		active := r.life.active
		r.mu.Unlock()
		if free && (holder == "" || !a.windowLive(holder)) {
			idle = append(idle, candidate{r, active})
		}
	}
	slices.SortFunc(idle, func(x, y candidate) int { return x.active.Compare(y.active) })
	for _, c := range idle {
		if over <= 0 {
			break
		}
		if a.closeIdle(c.r) {
			over--
		}
	}
}

// heldByWork reports whether work that outlives the session's turns keeps its run here, with r.mu and a.mu held: the run belongs to a
// subagent, from before its run was made until its task releases it, the session's background units still work and their results come back
// to it, or background tasks it started with /background still run, which its windows count until they end.
func (a *Agent) heldByWork(r *run) bool {
	return r.child != nil || a.life.subagents[r.sessionID()] || a.async != nil && a.async.liveFor(r.sessionID()) > 0 || r.background > 0
}

// closeIdle releases the run the same way close does while nothing keeps it here, and reports whether it released it. A run is kept while a
// window watches it, a turn runs, a live window holds it, it waits on its user (an approval, answers to its questions, or a choice about an
// account that ran out) or work outlives its turns. The time limits (park) and the live limit (evict) never override these (I1). The test
// and the drop are one step under the run lock and the agent lock, which a turn takes to start (start), a subagent's session to be marked
// (subagentOf) and a background unit to start (delegations.start), so none of them starts between the test and the drop.
func (a *Agent) closeIdle(r *run) bool {
	r.mu.Lock()
	holder := r.holder
	r.mu.Unlock()
	live := holder != "" && a.windowLive(holder)
	id := r.sessionID()
	asking := len(a.approvals.Pending(id)) > 0
	r.mu.Lock()
	a.mu.Lock()
	keep := len(r.life.clients) > 0 || r.busy || a.ctx.Err() != nil || r.holder != holder || live || asking || r.waitsOnUser() ||
		a.heldByWork(r)
	dropped := !keep && a.drop(r)
	if dropped {
		r.unkept, r.unkeptSeq = true, r.seq
	}
	a.mu.Unlock()
	r.mu.Unlock()
	if dropped {
		a.cacheRelease(r)
		a.closed(r, id, "")
	}
	return dropped
}

// close releases the session: it drops the run and stops its turn, ends the session's conversation in the store with the boundary reason
// given (an empty reason ends nothing), and gives up the session once its turn is over, so another process may run it.
func (a *Agent) close(r *run, reason string) {
	id := r.sessionID()
	a.mu.Lock()
	dropped := a.drop(r)
	a.mu.Unlock()
	if dropped {
		// A conversation that ends here has no cache edge worth a summary or an offload
		if reason == "" {
			a.cacheRelease(r)
		} else {
			a.cacheDrop(r)
		}
		a.closed(r, id, reason)
	}
}

// drop removes the run from the runs this process has and reports whether the run was among them under its id. The caller holds a.mu.
func (a *Agent) drop(r *run) bool {
	id := r.sessionID()
	if a.runs[id] != r {
		return false
	}
	delete(a.runs, id)
	return true
}

// revive gives the session's new run the details that its earlier run here left when it was released (runRemains), with a.mu held while
// nobody else has the new run yet: whether its last turn failed, what its model calls took, and the window that held it, which holds the
// session again as soon as it watches it (attach).
func (a *Agent) revive(r *run, id string) {
	left, ok := a.life.remains[id]
	if !ok {
		return
	}
	delete(a.life.remains, id)
	r.failed, r.spent, r.life.gone = left.failed, left.spent, left.holder
}

// carryQueue moves the messages queued on a run released a moment before to the session's next run, in the background. The caller holds
// r.mu. No message moves while icebath shuts down, because the store keeps each message for the process that takes the session next.
func (a *Agent) carryQueue(r *run) {
	if len(r.queue) == 0 || a.ctx.Err() != nil {
		return
	}
	// Messages sent after the run was released for lack of work continue in the session's next run and are never held there. Leave keeps
	// the rest
	if r.unkept {
		for i := range r.queue {
			if r.queue[i].seq > r.unkeptSeq {
				r.queue[i].idle = true
			}
		}
	}
	a.aside(func() { a.handOn(r) })
}

// closed does what releasing a dropped run takes besides the drop (close): it stops the run's turn, ends its watchers, keeps what the run
// leaves for the session's next run here (runRemains), and releases the session in the store once the turn is over (letGo).
func (a *Agent) closed(r *run, id, reason string) {
	// The state kept under the session id belongs to the session's newer run once that run is made, so the state is released only while no
	// newer run exists, in one step with taking the session
	unlock := a.life.owning.lock(id)
	r.mu.Lock()
	left := runRemains{failed: r.failed, spent: r.spent, holder: cmp.Or(r.holder, r.life.gone)}
	// Only a terminal's session is taken up again for a window that shows it (shown), so only its run leaves anything
	terminal := leftBehind(r.surface) && !r.delegated
	r.mu.Unlock()
	a.mu.Lock()
	_, again := a.runs[id]
	ended := again || a.ended[id]
	if !again {
		a.ended[id] = true
	}
	// A run released without its session ending leaves what the record does not keep for the session's next run here (revive). A session
	// that ended leaves nothing
	switch {
	case again:
	case reason == "" && terminal && a.ctx.Err() == nil:
		a.life.remains[id] = left
	default:
		delete(a.life.remains, id)
	}
	a.mu.Unlock()
	if !again {
		a.approvals.Unwatch(id, "the session was released before the prompt was answered")
	}
	unlock()
	a.tree.unpause(r)
	r.mu.Lock()
	if r.life.closing != nil {
		r.life.closing.Stop()
		r.life.closing = nil
	}
	// A turn running stops, and what waits is kept for when the session is run again, here or in the process that takes it
	r.halts(hooks.StopClosed)
	a.leave(r)
	// The windows that watched the run lose its stream and open the session again. They then show the stored session or the session's next
	// run, never a run that has ended
	for events := range r.watchers {
		delete(r.watchers, events)
		close(events)
	}
	r.mu.Unlock()
	a.stir()
	final := finalClosed
	if reason != "" {
		final = reason
	}
	if !ended {
		unheard(id, a.finalized(a.ctx, id, final, ""))
	}
	letGo := func() { a.letGo(r, id, reason) }
	if !a.aside(letGo) {
		letGo()
	}
}

// letGo ends the conversation for the released session with the reason given (an empty reason ends nothing), then gives up the session once
// its last turn here is over, unless the session ran again meanwhile.
func (a *Agent) letGo(r *run, id, reason string) {
	ctx := context.WithoutCancel(a.ctx)
	store, err := a.store()
	if err != nil {
		return
	}
	if reason != "" {
		if err := store.End(ctx, id, reason); err != nil && !errors.Is(err, sessions.ErrNotFound) {
			log.Warn().Str("session", id).Err(err).Msg("Could not end the session")
		}
	}
	waiting, stop := context.WithTimeout(ctx, stopGrace)
	err = a.life.gates.idle(waiting, id)
	stop()
	if err != nil {
		log.Warn().Str("session", id).Msg("A released session's turn did not end in time")
	}
	// Held until the session is given up, so a run made for it meanwhile either sees the session still owned or is seen here
	unlock := a.life.owning.lock(id)
	defer unlock()
	a.mu.Lock()
	_, again := a.runs[id]
	a.mu.Unlock()
	if again {
		return
	}
	// The tools release the state they kept for the session's last turn
	env := &tools.Env{Config: a.settings(r)}
	if session, err := store.Get(ctx, id); err == nil {
		env.Cwd = session.GetDirectory()
	}
	// The context engine that runs for the session ends with the messages the model reads. A session without one has nothing to end, and
	// its messages are not read
	if a.contexts != nil && a.contexts.Engine(id) != nil {
		messages, _ := store.Messages(ctx, id, sessions.Model)
		a.contexts.Close(id, messages)
	}
	a.tools.Ended(env, id)
	a.sessions.Release(ctx, id)
	if err := store.Disown(ctx, id); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		log.Warn().Str("session", id).Err(err).Msg("Could not give the session up")
	}
	// The memory that the session used goes back to the system once everything the session had is released
	if a.contexts != nil {
		a.contexts.Trim(env.Config, contexts.Trimming{Reason: contexts.TrimClosed, Force: true})
	}
}

// attach counts a terminal or a code editor watching the session. It is refused when it would open more sessions than a terminal or a
// profile allows, unless the terminal holds the session already, because a limit never keeps a connected terminal from a session it holds.
// A terminal that held the session until it went away holds it again when it comes back (windowGone).
func (a *Agent) attach(r *run, client string) error {
	if client == "" {
		client = "-"
	}
	r.mu.Lock()
	watched := len(r.life.clients) > 0
	_, mine := r.life.clients[client]
	held := r.holder == client || r.life.gone == client
	profile := r.profile
	r.mu.Unlock()
	if !mine && !held {
		perTerminal, perProfile := a.config.GetInt(sessionsconfig.MaxOpenPerTerminal), a.config.GetInt(sessionsconfig.MaxLivePerProfile)
		terminalCount, profileCount := 0, 0
		for _, other := range a.held() {
			if other == r {
				continue
			}
			other.mu.Lock()
			if other.life.clients[client] > 0 {
				terminalCount++
			}
			// OwnedElsewhere applies the same test to other processes: profile sessions they run, subagents left out
			if other.profile == profile && !other.delegated {
				profileCount++
			}
			other.mu.Unlock()
		}
		// Other icebaths that share these settings add the profile sessions they run
		if store, err := a.store(); err == nil {
			if elsewhere, err := store.OwnedElsewhere(a.ctx, profile, true); err == nil {
				profileCount += elsewhere
			}
		}
		switch {
		case terminalCount >= perTerminal:
			return fmt.Errorf("This terminal has %s open, which is its limit.", strs.Count(terminalCount, "session"))
		case !watched && profileCount >= perProfile:
			return fmt.Errorf("Profile %s has %s open, which is its limit.", profile, strs.Count(profileCount, "session"))
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.life.clients == nil {
		r.life.clients = map[string]int{}
	}
	r.life.clients[client]++
	if r.life.closing != nil {
		r.life.closing.Stop()
		r.life.closing = nil
	}
	if r.holder == "" && r.life.gone == client {
		r.holder, r.life.gone = client, ""
	}
	a.aside(func() { a.advise(r) })
	a.stir()
	return nil
}

// advise puts the low disk question to the session's window, at most once a week from this process.
func (a *Agent) advise(r *run) {
	a.mu.Lock()
	due := time.Since(a.life.advised) >= 7*24*time.Hour
	if due {
		a.life.advised = time.Now()
	}
	a.mu.Unlock()
	if !due {
		return
	}
	store, err := a.store()
	if err != nil {
		return
	}
	lines, ask := sessions.Advice(a.ctx, store, a.config, "/")
	if !ask {
		a.mu.Lock()
		a.life.advised = time.Time{}
		a.mu.Unlock()
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a.notify(r, "⚠ "+strings.Join(lines, "\n\n"))
}

// named returns the session title in quotes, or the fallback when the session has no title.
func (a *Agent) named(r *run, fallback string) string {
	store, err := a.store()
	if err != nil {
		return fallback
	}
	session, err := store.Get(a.ctx, r.sessionID())
	if err != nil || session.GetTitle() == "" {
		return fallback
	}
	return "“" + session.GetTitle() + "”"
}

// detach counts a window's watch as ended. Once no window watches the session, it is released after the window close delay while no turn
// runs, or once its turn ends and it stays idle past the reply close delay (park). The last window to leave is remembered with the time it
// left, so a watch that ended only to open again, as after a dropped connection, never lets the session be released to make room (evict).
func (a *Agent) detach(r *run, client string) {
	if client == "" {
		client = "-"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.life.clients[client]--; r.life.clients[client] <= 0 {
		delete(r.life.clients, client)
	}
	a.stir()
	if len(r.life.clients) > 0 {
		return
	}
	r.life.left, r.life.leftAt = client, time.Now()
	a.park(r, a.config.GetDuration(sessionsconfig.KeptAfterWindow))
}

// rejoining reports whether the window that last stopped watching the run may still be about to watch it again, with r.mu held: its
// terminal still reaches the server, and the window close delay since it left has not passed, or there is no such delay.
func (a *Agent) rejoining(r *run) bool {
	if r.life.left == "" || len(r.life.clients) > 0 {
		return false
	}
	delay := a.config.GetDuration(sessionsconfig.KeptAfterWindow)
	return (delay <= 0 || time.Since(r.life.leftAt) < delay) && a.windowLive(r.life.left)
}

// park schedules the release of a session that no window watches, after the delay a setting gives, r.mu held. A delay of zero keeps the
// session running here until a window watches it again. The release happens only while nothing keeps the session here (closeIdle).
func (a *Agent) park(r *run, after time.Duration) {
	if after <= 0 {
		return
	}
	if r.life.closing != nil {
		r.life.closing.Stop()
	}
	r.life.closing = time.AfterFunc(after, func() {
		r.mu.Lock()
		r.life.closing = nil
		r.mu.Unlock()
		// Sessions that still run when icebath closes are given up by its shutdown, and a session that a live window holds stays, so the
		// prompt it waits on reaches the user. The session is released once that window is gone. A subagent's session is released by its
		// task when the task ends, and a session with background subagents still working stays for their results. Its next reply parks it
		// again
		if a.closeIdle(r) || !a.holds(r) {
			return
		}
		// A session kept because it waits on its user is looked at again after the same delay, so it is released once it no longer waits
		asking := len(a.approvals.Pending(r.sessionID())) > 0
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.life.closing == nil && len(r.life.clients) == 0 && !r.busy && (asking || r.waitsOnUser()) {
			a.park(r, after)
		}
	})
}

// shutdown gives up the sessions this process runs when the server stops, and their hooks hear that it shuts down. None of the sessions
// ends, and the next process that writes a session takes it.
func (a *Agent) shutdown() {
	// Background results claimed for a session but never read go back to the ledger, told by the process that runs the session next
	if a.async != nil {
		var owed []string
		for _, r := range a.held() {
			r.mu.Lock()
			for _, q := range r.queue {
				if q.owed != "" {
					owed = append(owed, q.owed)
				}
			}
			r.mu.Unlock()
		}
		a.mu.Lock()
		for _, kept := range a.left {
			for _, q := range kept {
				if q.owed != "" {
					owed = append(owed, q.owed)
				}
			}
		}
		a.mu.Unlock()
		a.async.mu.Lock()
		a.async.returned = append(a.async.returned, owed...)
		a.async.mu.Unlock()
		a.async.returning()
	}
	store, err := a.store()
	if err != nil {
		return
	}
	a.mu.Lock()
	ids := slices.Collect(maps.Keys(a.runs))
	a.mu.Unlock()
	ctx := context.Background()
	for _, id := range ids {
		unheard(id, a.endSession(ctx, id, finalShutdown, ""))
		if err := store.Disown(ctx, id); err != nil {
			log.Debug().Str("session", id).Err(err).Msg("Could not give the session up")
		}
	}
}

// recordRoute records the route that a turn step really runs on in the session record, in one write and only when the route differs from
// the stored route: the provider, its account, the model, the address in the form its settings write it with every ${NAME} kept, the effort
// and the speed in its requests, and why the step runs off the session's own settings. The caller does not hold the run's lock.
func (a *Agent) recordRoute(ctx context.Context, r *run, settings *config.Config, instance provider.Instance, route provider.Route) {
	model, named, account, address := route.Model, route.Provider, route.Account, route.Shown()
	effort, from, speed := a.effort(r), r.stands(), ""
	if asked := a.facts(ctx, settings, route).AskedTier(a.requestFields(r, settings, route, nil)); asked != "" {
		speed = provider.TierWord(asked)
	}
	key := recordKey(named, account, model, address, effort, speed, from)
	r.mu.Lock()
	same := r.life.route == key
	r.life.route = key
	r.mu.Unlock()
	if same {
		return
	}
	store, err := a.store()
	if err == nil {
		err = store.Update(ctx, r.sessionID(), sessions.Change{Model: &model, Provider: &named, BaseURL: &address, Account: &account,
			Effort: &effort, Speed: &speed, RouteFrom: &from})
	}
	if err != nil {
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Could not record the route the session runs on")
		// The next step writes it again
		r.mu.Lock()
		if r.life.route == key {
			r.life.route = ""
		}
		r.mu.Unlock()
	}
}

// recordKey returns the key that separates one route in the session record from another: the provider, account, model, address, effort,
// speed and why the session runs there.
func recordKey(named, account, model, address, effort, speed, from string) string {
	return strings.Join([]string{named, account, model, address, effort, speed, from}, "\x00")
}

// recordedRoute returns the route stored in the session record, in the recordKey form, so a step on the same route writes nothing.
func recordedRoute(session *sessionsv1.Session) string {
	return recordKey(session.GetProvider(), session.GetAccount(), session.GetModel(), session.GetBaseUrl(), session.GetEffort(),
		session.GetSpeed(), session.GetRouteFrom())
}

// storedPick returns the model and route a resumed session runs when its model settings hold a chosen route or a model lock and its
// own settings name no model, and false otherwise
func storedPick(session *sessionsv1.Session) (string, sessions.RuntimeRoute, bool) {
	if own := sessions.OverridesOf(session); own != nil && own.Values[agentconfig.Model] != nil {
		return "", sessions.RuntimeRoute{}, false
	}
	var held map[string]json.RawMessage
	if json.Unmarshal([]byte(session.GetModelConfig()), &held) != nil || held[sessions.ChosenRouteKey] == nil && held[sessions.ModelLockKey] == nil {
		return "", sessions.RuntimeRoute{}, false
	}
	model, route := sessions.ResumeRoute(session)
	return model, route, model != ""
}

// divert keeps a message that the store refused for good in a separate file for the session, and tells the session once. It returns the
// store's error for any other failure, and for a run without a session. A session that the store no longer has keeps no file, and the
// refusal says so. The file is written under the hold that a delete waits for, so a delete that commits meanwhile removes the file once it
// is written. The caller holds neither the run's lock nor a hold on the files beside the store.
func (a *Agent) divert(r *run, err error, message *sessionsv1.Message) error {
	if !errors.Is(err, sessions.ErrHalted) {
		return err
	}
	// The id is read before the hold, so no lock of the run is taken while a delete waits for the write. Without an id there is no file
	// to keep the message in
	id := r.sessionID()
	if strings.TrimSpace(id) == "" {
		return err
	}
	path, divertErr := func() (string, error) {
		// A delete of the session waits for the write, or the write finds the session gone
		defer a.sessions.Writing()()
		// A halted store still answers reads. Any other failure to read keeps the message
		if store, err := a.store(); err == nil {
			if _, err := store.Get(a.ctx, id); errors.Is(err, sessions.ErrNotFound) {
				return "", errors.New("The session was deleted, so its messages were not set aside.")
			}
		}
		return sessions.Divert(a.config.Dir(), id, message)
	}()
	if divertErr != nil {
		return errors.Join(err, divertErr)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.life.diverted {
		r.life.diverted = true
		a.notify(r, "⚠ "+err.Error()+"\n\nThis session's messages are kept in "+path+" until the database is fixed.")
	}
	return nil
}
