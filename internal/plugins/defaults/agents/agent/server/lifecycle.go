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

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// finalClosed and finalShutdown are the on_session_finalize reasons used when releasing a session normally or during shutdown.
const (
	finalClosed   = "closed"
	finalShutdown = "shutdown"
)

// Windows tracks client windows connected to this server.
type Windows interface {
	// Live reports whether the window with id is still connected.
	Live(id string) bool
	// OnGone registers fn to run when a window disconnects.
	OnGone(fn func(id string))
	// MoveViews moves open views on from in profile to to when a live session compacts.
	MoveViews(profile, from, to string)
}

// Attended connects the window tracker so sessions held by disconnected windows can transfer to the next writer.
func (a *Agent) Attended(windows *server.Windows) {
	if windows == nil {
		return
	}
	a.mu.Lock()
	a.life.windows = windows
	a.mu.Unlock()
	windows.OnGone(a.windowGone)
}

// moveViews migrates active window view handles from previous to next when a live session compacts onto a continuation ID.
func (a *Agent) moveViews(profile, previous, next string) {
	if previous == "" || next == "" || previous == next {
		return
	}
	a.mu.Lock()
	windows := a.life.windows
	a.mu.Unlock()
	if windows != nil {
		windows.MoveViews(profile, previous, next)
	}
}

// agentLife tracks server-level session lifecycle state outside individual runs.
type agentLife struct {
	turns map[string]time.Time
	// Last low-disk warning timestamp shown to a window.
	advised time.Time
	// Serializes turns per session ID across runs in this process.
	gates turnGates
	// Connected window tracker (nil until Attended is called).
	windows Windows
	// Reports whether a profile directory operation is active, blocking new session takes (nil until Halting is called).
	halted func(profile string) bool
	// Serializes take and release operations per session ID.
	owning keyedLocks
	// Count of in-flight session takes per profile (under a.mu). StopProfile waits until zero.
	taking map[string]int
	// Maps each profile to a pending credential-adoption notice shown in its next new session.
	adopted map[string]string
	// Subagent sessions with runs held by a task, preventing premature eviction or release (under a.mu).
	subagents map[string]bool
	// Ephemeral state preserved across idle release and revival per session ID (under a.mu).
	remains map[string]runRemains
}

// subagentOf marks or clears session as actively held by a subagent task.
func (a *Agent) subagentOf(session string, held bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if held {
		a.life.subagents[session] = true
		return
	}
	delete(a.life.subagents, session)
}

// Halting registers a predicate that blocks taking sessions in profiles being moved or deleted.
func (a *Agent) Halting(halted func(profile string) bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.life.halted = halted
}

// newAgentLife initializes an empty agentLife.
func newAgentLife() *agentLife {
	return &agentLife{turns: map[string]time.Time{}, adopted: map[string]string{}, subagents: map[string]bool{}, taking: map[string]int{},
		remains: map[string]runRemains{}}
}

// runLife tracks per-run client attachment, activity, and release state.
type runLife struct {
	clients map[string]int
	// Client streams counted in clients whose watcher is not registered yet, because a stream reads what it opens with between
	// attaching and registering (attachOpening).
	opening int
	active  time.Time
	closing *time.Timer
	// Stored route in recordKey format, or empty if unknown.
	route string
	// Admission IDs for interrupted-turn pickup. Non-empty resuming prevents duplicate pickup while active.
	resumed, resuming string
	// Deferred title update callback run after the turn ends.
	title func()
	// Whether refused messages have been diverted to a set-aside file and the user notified.
	diverted bool
	// Whether the session was told that a store outage holds its messages (outage.go).
	backlogged bool
	// Disconnected window that held the session and reclaims ownership if it reconnects first.
	gone string
	// Whether a store ownership recheck is in flight.
	reclaiming bool
	// Last detached window and detachment timestamp for reconnection grace checks.
	left   string
	leftAt time.Time
}

// runRemains preserves ephemeral run state across an idle release for the next run (revive).
type runRemains struct {
	failed bool
	spent  spent
	holder string
}

// processKey returns this process's unique key in the shared settings directory, or empty if none.
func (a *Agent) processKey() string {
	return a.sessions.Key()
}

// take returns the existing run for session or acquires ownership in store, reviving preserved state and re-queuing pending inputs.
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
	// Allow idle-released sessions from this process to revive regardless of length.
	if err := a.fits(session); err != nil && !released {
		return nil, false, err
	}
	// Increment taking before checking halted so StopProfile waits for in-flight takes.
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
	// Serialize take and release per session ID so release never drops a newly taken run.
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
	// User rows a previous process stored while they waited behind a turn were never drained, because the queue they sat in is
	// gone, so they leave the model's view before this process replays the transcript. Opening the session does not reopen it.
	if retired, err := store.RetireQueued(a.ctx, id); err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Could not retire undrained queued prompts of the session")
	} else if retired > 0 {
		log.Info().Str("session", id).Int("prompts", retired).Msg("Retired queued prompts a previous process never drained")
	}
	// Read the session record again after acquiring ownership and initialize first-run settings.
	if read, err := store.Get(a.ctx, id); err == nil {
		session = read
	}
	fixed, said, err := a.fix(a.ctx, store, session)
	switch {
	case err != nil:
		log.Warn().Str("session", id).Err(err).Msg("Failed to initialize session settings on first run")
	case fixed != nil:
		session = fixed
	default:
		// A session opened again takes up its profile's current reasoning effort unless it chose one (policyrefresh.go).
		if refreshed := a.refreshPolicy(a.ctx, store, session); refreshed != nil {
			session = refreshed
		}
	}
	var shown int64
	if _, last, _, err := store.TranscriptMark(a.ctx, id); err == nil {
		shown = last
	}
	// Read prior stored notices before registering the run so self-generated notices are not read twice.
	notices := noticesOf(a.ctx, store, id)
	a.mu.Lock()
	r = a.runs[id]
	made := r == nil
	if made {
		// Clear any previous end mark so finalize hooks can run again if the session reopens.
		delete(a.ended, id)
		r = &run{profile: session.GetProfile(), watchers: map[chan *agentv1.WatchResponse]*backlog{},
			life: runLife{active: time.Now(), route: recordedRoute(session)}, oneshot: session.GetSource() == oneshotSource,
			delegated: session.GetRelation() == sessions.RelationSubagent,
			client:    storedClient(session), overrides: sessions.OverridesOf(session), skills: storedSkills(session), shown: shown, stir: a.stir,
			surface: surfaceOf(session), title: session.GetTitle(), notices: notices, known: session, sequencer: &a.sequencer,
			dirSeen: session.GetDirectory(), showing: showing{defs: a.tools}}
		r.mu.Named("run")
		// Restore stored route or model lock unless overridden by session settings, so fallbacks do not stick.
		if model, route, ok := storedPick(session); ok {
			r.model = model
			if route.Provider != nil {
				r.provider = *route.Provider
			}
		}
		r.session.Store(&id)
		// Restore ephemeral state preserved when the previous run was released.
		a.revive(r, id)
		// Track checkpoint restoration cutoff since the session's last activity.
		r.restored = time.Now()
		if updated := session.GetUpdated(); updated != nil {
			r.restored = updated.AsTime()
		}
		// Restore account selections from the session record.
		r.seat = a.seatOf(store, session, r.sessionID)
		a.runs[id] = r
	}
	a.mu.Unlock()
	// Unblock any prior release now that the new run is registered.
	unlock()
	if !made {
		return r, false, nil
	}
	// If the profile became halted while taking the run, release it.
	if halted != nil && halted(session.GetProfile()) {
		a.close(r, "")
		return nil, false, connect.NewError(connect.CodeFailedPrecondition, "The profile "+session.GetProfile()+" is being renamed or "+
			"deleted. Try again in a moment.")
	}
	// Start background title and ownership watchers.
	a.titling.Do(func() {
		a.aside(a.followTitles)
		a.aside(a.followOwners)
	})
	a.approvals.Watch(id, func() { a.prompted(r, id) })
	a.approvals.WatchDeliverable(id, func() bool { return a.canAnswer(r, server.RequestApproval) })
	// Resume watching parked goals on session load.
	if g := goalOf(session); g != nil && g.Status == agentconfig.GoalActive && g.parked() {
		a.watchGoal(r)
	}
	// Restore any persisted session approval mode and notify the user if it overrides the profile default.
	if mode := session.GetApprovalMode(); a.approvals.Restore(a.settings(r), id, mode) {
		if kept := approvals.ModeKept(a.settings(r), mode); kept != "" {
			a.warn(r, kept)
		}
	}
	if said != "" {
		a.tell(r, said)
	}
	// Re-queue pending messages and recover interrupted turn admissions.
	a.pickUp(a.ctx, store, r)
	a.aside(func() { a.async.pending(r) })
	a.adoptWaits(r.profileName(), id)
	a.uncut(a.ctx, r)
	a.stir()
	a.evict(r)
	return r, true, nil
}

// taken decrements the in-flight take count for profile.
func (a *Agent) taken(profile string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.life.taking[profile]--; a.life.taking[profile] <= 0 {
		delete(a.life.taking, profile)
	}
}

// recheckOwners signals followOwners to verify session ownership without blocking.
func (a *Agent) recheckOwners() {
	select {
	case a.rechecks <- struct{}{}:
	default:
	}
}

// followOwners checks stored session ownership when signaled, reclaiming runs with lapsed ownership.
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

// reclaim re-acquires store ownership for a running session if another process cleared it while paused, or closes the run if another live
// process took it over.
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
		// Serialize with release so a released run is not re-owned.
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
			log.Info().Str("session", id).Msg("Restored ownership of running session after another process released it")
			a.stir()
		case errors.As(err, &elsewhere):
			log.Warn().Str("session", id).Str("owner", elsewhere.Owner.Key).
				Msg("Closed local run after another process took ownership")
			a.close(r, "")
		case !errors.Is(err, sessions.ErrNotFound):
			log.Warn().Str("session", id).Err(err).Msg("Failed to restore ownership of running session")
		}
	}
	if !a.aside(look) {
		done()
	}
}

// runOf returns the run for session, acquiring it if needed.
func (a *Agent) runOf(store sessions.Store, session *sessionsv1.Session) (*run, error) {
	r, _, err := a.take(store, session)
	return r, err
}

// gate resolves and authorizes the run for a client window write request.
func (a *Agent) gate(ctx context.Context, profile, id string) (*run, error) {
	return a.gated(ctx, profile, id, false)
}

// gateSend is gate for a message a client sends. A message is the one write that continues a finished scheduled run filed in the
// inbox as the client's chat. A stop, an answer or a setting leaves the run as it is.
func (a *Agent) gateSend(ctx context.Context, profile, id string) (*run, error) {
	return a.gated(ctx, profile, id, true)
}

// gateEnd is gate for ending or closing a session. A window that shares the sessions of the window hosting them writes beside the
// holder, but the session's life stays the holder's, as it does for a second client of a server: such a window is refused.
func (a *Agent) gateEnd(ctx context.Context, profile, id string) (*run, error) {
	r, err := a.gated(ctx, profile, id, false)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !a.mayWrite(r, server.WindowID(ctx), server.Own(ctx)) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, heldElsewhere)
	}
	return r, nil
}

// heldElsewhere refuses a window that shares a session the end of it, which stays with the window that holds it.
const heldElsewhere = "This session is open in another window, and only that window can end or close it. Start a new session here instead."

// beside reports whether the caller in ctx is a window that shares r with the window holding it. Such a window writes beside the
// holder and never ends, closes or replaces the session.
func (a *Agent) beside(ctx context.Context, r *run) bool {
	window := server.WindowID(ctx)
	if window == "" || !server.Attached(ctx, r.sessionID()) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.holder != "" && r.holder != window
}

// gated resolves and authorizes the run for a client window write request, continuing a finished inbox run first when sending.
func (a *Agent) gated(ctx context.Context, profile, id string, sending bool) (*run, error) {
	session, crossed, err := a.currentSession(ctx, profile, id)
	if err != nil {
		return nil, err
	}
	if crossed {
		return nil, continuedElsewhere()
	}
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	window := server.WindowID(ctx)
	own := server.Own(ctx)
	// Only the board's dispatcher continues a kanban worker's transcript, through the runner and never through a client. A client
	// writing to it would make a second writer in the task's workspace that the board can neither see nor supervise. The check covers
	// the session a resume of it loads and every compression segment that resume reads.
	// A lineage read that fails must never lock an ordinary session out, so the write goes on unclassified and the failure is logged.
	// Only a found kanban source refuses.
	if owned, err := sessions.KanbanOwned(ctx, store, session.GetId()); err != nil {
		log.Warn().Str("session", session.GetId()).Err(err).Msg("Could not tell whether the session is a kanban worker's transcript, " +
			"so the write goes on unclassified")
	} else if owned {
		return nil, connect.NewError(connect.CodeFailedPrecondition, sessions.KanbanRefusal(session.GetId()).Error())
	}
	// A finished scheduled run filed in the inbox becomes an ordinary chat of the client that sends a message to it, once. A run that
	// is still replying stays read-only.
	if sending && (window != "" || own) {
		continued, err := a.continueInbox(ctx, store, session, window)
		if err != nil {
			return nil, err
		}
		session = continued
	}
	r, made, err := a.take(store, session)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	const another = "This session is open in another window. Clone it to continue here."
	switch {
	case made && (window != "" || own):
		// A window never steals a session claimed by a connected window. Server-internal callers without a window
		// can write without taking ownership.
		if window != "" && a.claimed(r.life.gone, window) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, another)
		}
		if r.holder == "" && window != "" && leftBehind(r.surface) && !r.delegated {
			r.holder, r.life.gone = window, ""
		}
	case made:
		return nil, connect.NewError(connect.CodeFailedPrecondition, "This session belongs to another window. Clone it to continue here.")
	case r.holder == window && (window != "" || own):
	case r.holder == "" && a.claimed(r.life.gone, window):
		return nil, connect.NewError(connect.CodeFailedPrecondition, another)
	case r.holder == "" && r.life.gone != "" && window != "":
		// The window that held the session takes it back, and any other window takes it over once that window is gone for good.
	case r.holder == "" && own && leftBehind(r.surface):
		return r, nil
	case r.holder == "":
		return nil, connect.NewError(connect.CodeFailedPrecondition, "The server runs this session for "+r.surface+". Clone it to continue here.")
	case window != "" && server.Attached(ctx, session.GetId()):
		// A window that shares the sessions of the window hosting them writes beside the holder and never takes the session over.
		return r, nil
	default:
		return nil, connect.NewError(connect.CodeFailedPrecondition, another)
	}
	if r.holder != window {
		r.holder, r.life.gone = window, ""
		a.stir()
	}
	return r, nil
}

// HeldBy returns the window ID holding session in this process, or empty if unheld.
func (a *Agent) HeldBy(session string) string {
	if r := a.here(session); r != nil {
		return r.heldBy()
	}
	return ""
}

// surfaceOf returns the active surface for session.
func surfaceOf(session *sessionsv1.Session) string {
	return sessions.Surface(session)
}

// leftBehind reports whether surf belongs to an interactive client or a shell session that can be reclaimed by a window.
func leftBehind(surf string) bool {
	return surface.IsReclaimable(surf)
}

// windowLive reports whether window id is still connected (unknown windows count as live).
func (a *Agent) windowLive(id string) bool {
	a.mu.Lock()
	windows := a.life.windows
	a.mu.Unlock()
	return windows == nil || windows.Live(id)
}

// writable checks whether the requesting window may write to session without taking ownership.
func (a *Agent) writable(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	r := a.serving(ctx, id)
	if r == nil {
		return nil
	}
	activeID := r.sessionID()
	window := server.WindowID(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case a.mayWrite(r, window, server.Own(ctx)):
		return nil
	case r.holder != "" && server.Attached(ctx, activeID) && sessions.Ending(ctx):
		// The session's life stays the holder's: a window beside it never ends or deletes it.
		return connect.NewError(connect.CodeFailedPrecondition, heldElsewhere)
	case r.holder != "" && server.Attached(ctx, activeID):
		// A window that shares the sessions of the window hosting them writes beside the holder.
		return nil
	case r.holder == "" && !a.claimed(r.life.gone, window):
		return connect.NewError(connect.CodeFailedPrecondition, "The server runs this session for "+r.surface+". Clone it to change it here.")
	}
	return connect.NewError(connect.CodeFailedPrecondition, "This session is open in another window. Clone it to change it here.")
}

// claimed reports whether a window other than window still has the claim of gone, the window that held a session and disconnected.
// The claim lasts while that window is connected or may still reconnect, so a window that never returns stops keeping others out.
func (a *Agent) claimed(gone, window string) bool {
	return gone != "" && gone != window && a.windowLive(gone)
}

// mayWrite reports whether window/own is authorized to write to r. After a holder disconnects, that window can resume writing
// when it reconnects, and other windows can take over once the claim expires (matching gated handoff). Caller holds r.mu.
func (a *Agent) mayWrite(r *run, window string, own bool) bool {
	switch {
	case r.holder != "":
		return r.holder == window && (window != "" || own)
	case a.claimed(r.life.gone, window):
		return false
	case r.life.gone != "" && window != "":
		return true
	case r.child != nil:
		return own
	}
	return own && leftBehind(r.surface)
}

// mayEndUnheld checks whether window may end or interrupt unheld session tip, returning a refusal error if blocked.
// Disconnected holders keep their claim while reconnectable, sessions owned by another live process report that owner,
// missing sessions return the store error, and kanban worker transcripts remain owned by their board.
func (a *Agent) mayEndUnheld(ctx context.Context, tip, window string) error {
	a.mu.Lock()
	left := a.life.remains[tip]
	a.mu.Unlock()
	if a.claimed(left.holder, window) {
		return connect.NewError(connect.CodeFailedPrecondition, heldElsewhere)
	}
	if err := a.elsewhere(tip); err != nil {
		return err
	}
	store, err := a.store()
	if err != nil {
		return err
	}
	// A lineage read that fails never locks an ordinary session out: only a found kanban source refuses.
	if owned, err := sessions.KanbanOwned(ctx, store, tip); err == nil && owned {
		return connect.NewError(connect.CodeFailedPrecondition, sessions.KanbanRefusal(tip).Error())
	}
	return nil
}

// windowGone forgets the sessions disconnected window id wrote to, clears holder on runs it owned and schedules idle release if
// unwatched.
func (a *Agent) windowGone(id string) {
	a.untouch(id)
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

// evict releases idle runs (oldest activity first) when the total live count exceeds MaxLive.
func (a *Agent) evict(taken *run) {
	limit := a.config.GetInt(sessionsconfig.MaxLive)
	if limit <= 0 {
		return
	}
	// Never acquire r.mu under a.mu because starting turns acquire a.mu under r.mu.
	held := a.held()
	over := len(held) - limit
	// Count sessions owned by other processes toward the live limit.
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

// heldByWork reports whether active subagents, background tasks or side questions require keeping r open, so their answers reach the
// session's watchers. Caller holds r.mu and a.mu.
func (a *Agent) heldByWork(r *run) bool {
	return r.child != nil || a.life.subagents[r.sessionID()] || a.async.liveFor(r.sessionID()) > 0 || r.background > 0 || r.asking > 0
}

// closeIdle atomically drops and releases r if no client, turn, live holder, user prompt, or background work keeps it open.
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
		// An editor's session that nobody is left in is ended, not only released (left.go).
		a.editorLeft(id)
	}
	return dropped
}

// close drops r, stops its turn, optionally ends the conversation with reason, and releases store ownership.
func (a *Agent) close(r *run, reason string) {
	id := r.sessionID()
	a.mu.Lock()
	dropped := a.drop(r)
	a.mu.Unlock()
	if dropped {
		// Only flush cache state when transferring or ending a conversation.
		if reason == "" {
			a.cacheRelease(r)
		} else {
			a.cacheDrop(r)
		}
		a.closed(r, id, reason)
	}
}

// drop removes r from a.runs if still registered. Caller holds a.mu.
func (a *Agent) drop(r *run) bool {
	id := r.sessionID()
	if a.runs[id] != r {
		return false
	}
	delete(a.runs, id)
	return true
}

// revive restores ephemeral state left by the previous run onto r. Caller holds a.mu.
func (a *Agent) revive(r *run, id string) {
	left, ok := a.life.remains[id]
	if !ok {
		return
	}
	delete(a.life.remains, id)
	r.failed, r.spent, r.life.gone = left.failed, left.spent, left.holder
}

// carryQueue transfers queued messages from a released run to the session's next run. Caller holds r.mu.
func (a *Agent) carryQueue(r *run) {
	if len(r.queue) == 0 || a.ctx.Err() != nil {
		return
	}
	// Messages queued after an idle release continue immediately in the next run.
	if r.unkept {
		for i := range r.queue {
			if r.queue[i].seq > r.unkeptSeq {
				r.queue[i].idle = true
			}
		}
	}
	a.aside(func() { a.handOn(r) })
}

// closed tears down a dropped run, stops its turn, notifies watchers, preserves remains, and starts async release (letGo).
func (a *Agent) closed(r *run, id, reason string) {
	// Guard state cleanup with owning lock so it never races with a new take.
	unlock := a.life.owning.lock(id)
	r.mu.Lock()
	left := runRemains{failed: r.failed, spent: r.spent, holder: cmp.Or(r.holder, r.life.gone)}
	// Only sessions of an interactive client preserve state for window reconnection.
	reclaimable := leftBehind(r.surface) && !r.delegated
	r.mu.Unlock()
	a.mu.Lock()
	_, again := a.runs[id]
	ended := again || a.ended[id]
	if !again {
		a.ended[id] = true
	}
	// Preserve ephemeral state only for idle releases without ending the session.
	switch {
	case again:
	case reason == "" && reclaimable && a.ctx.Err() == nil:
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
	r.idler.stop()
	// Halt any running turn and save pending items for the next run.
	r.halts(hooks.StopClosed)
	a.leave(r)
	// Close watcher streams so clients reopen the new or stored session.
	for events := range r.watchers {
		delete(r.watchers, events)
		close(events)
	}
	// A released run is never watched again, so its retained events can only be replayed to nobody, and the events it still publishes
	// while its turn winds down are not numbered or retained.
	a.sequencer.forget(r)
	r.sequencer = nil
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

// letGo ends the conversation if reason is non-empty, waits for the turn to finish, and releases tools, contexts, and store ownership.
func (a *Agent) letGo(r *run, id, reason string) {
	ctx := context.WithoutCancel(a.ctx)
	// Attachments staged for a message that was never sent go with the run.
	a.unstage(ctx, id)
	store, err := a.store()
	if err != nil {
		return
	}
	if reason != "" {
		if err := store.End(ctx, id, reason); err != nil && !errors.Is(err, sessions.ErrNotFound) {
			log.Warn().Str("session", id).Err(err).Msg("Failed to end session")
		}
		// An ended session lets go of the example messages it started with (prefills.go).
		a.examples.drop(id)
	}
	waiting, stop := context.WithTimeout(ctx, stopGrace)
	err = a.life.gates.idle(waiting, id)
	stop()
	if err != nil {
		log.Warn().Str("session", id).Msg("Released session turn did not finish within grace period")
	}
	// Extension cards that waited for the reply the release ended are written now (extended.go).
	a.keepCards(ctx, store, r)
	// Hold owning lock while checking a.runs and disowning so a concurrent take cannot race.
	unlock := a.life.owning.lock(id)
	defer unlock()
	a.mu.Lock()
	_, again := a.runs[id]
	a.mu.Unlock()
	if again {
		return
	}
	// Release tool state held for the session.
	env := &tools.Env{Config: a.settings(r)}
	if session, err := store.Get(ctx, id); err == nil {
		env.Cwd = session.GetDirectory()
	}
	// If a context engine is active for the session, close it.
	if a.contexts != nil && a.contexts.Engine(id) != nil {
		messages, _ := store.Messages(ctx, id, sessions.Model)
		a.contexts.Close(id, messages)
	}
	a.tools.Ended(env, id)
	a.sessions.Release(ctx, id)
	if err := store.Disown(ctx, id); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		log.Warn().Str("session", id).Err(err).Msg("Failed to release session ownership")
	}
	// Trim context memory after all session resources are released.
	if a.contexts != nil {
		a.contexts.Trim(env.Config, contexts.Trimming{Reason: contexts.TrimClosed, Force: true})
	}
}

// attach registers a client watcher on r, enforcing per-window and per-profile live session limits.
func (a *Agent) attach(r *run, client string) error {
	return a.attaching(r, client, false)
}

// attachOpening is attach for a stream that registers its watcher on r only after it read what it opens with. Until the stream
// calls streamOpened, once it registered its watcher or gave up, it counts among r's client streams without a watcher, so a watcher
// that is no client's, such as a chat app's, still counts as one that answers prompts (canAnswerLocked).
func (a *Agent) attachOpening(r *run, client string) error {
	return a.attaching(r, client, true)
}

// streamOpened ends the opening of a client stream attachOpening attached. Requires r.mu.
func (r *run) streamOpened() {
	r.life.opening = max(r.life.opening-1, 0)
}

// attaching is attach, counting the client's stream as opening when opening is set.
func (a *Agent) attaching(r *run, client string, opening bool) error {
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
		perWindow, perProfile := a.config.GetInt(sessionsconfig.MaxOpenPerWindow), a.config.GetInt(sessionsconfig.MaxLivePerProfile)
		windowCount, profileCount := 0, 0
		for _, other := range a.held() {
			if other == r {
				continue
			}
			other.mu.Lock()
			if other.life.clients[client] > 0 {
				windowCount++
			}
			// Only count non-subagent profile sessions to match OwnedElsewhere semantics.
			if other.profile == profile && !other.delegated {
				profileCount++
			}
			other.mu.Unlock()
		}
		// Add non-subagent profile sessions owned by other processes.
		if store, err := a.store(); err == nil {
			if elsewhere, err := store.OwnedElsewhere(a.ctx, profile, true); err == nil {
				profileCount += elsewhere
			}
		}
		switch {
		case windowCount >= perWindow:
			return fmt.Errorf("This window has %s open, which is its limit. Close one of them first.", strs.Count(windowCount, "session"))
		case !watched && profileCount >= perProfile:
			return fmt.Errorf("Profile %s has %s open, which is its limit. Close one of them first.", profile,
				strs.Count(profileCount, "session"))
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.life.clients == nil {
		r.life.clients = map[string]int{}
	}
	r.life.clients[client]++
	if opening {
		r.life.opening++
	}
	// A client that was not attached opens the session, unless it reconnects (sessionopen.go). The count is read under the same lock
	// that raised it, so two streams of one client attaching at once open the session once.
	if r.life.clients[client] == 1 {
		a.openedBy(r, client)
	}
	if r.life.closing != nil {
		r.life.closing.Stop()
		r.life.closing = nil
	}
	// A disconnected holder reclaims the run by watching it. Any other window can take over once that claim expires, matching shown.
	lapsed := r.life.gone != "" && client != "-" && !a.claimed(r.life.gone, client) && leftBehind(r.surface) && !r.delegated
	if r.holder == "" && (r.life.gone == client || lapsed) {
		r.holder, r.life.gone = client, ""
	}
	a.aside(func() { a.advise(r) })
	// A client watching the session again keeps it open (closes.go).
	a.aside(func() { a.watchedAgain(r) })
	a.stir()
	return nil
}

// advise shows a low-disk warning to the session window at most once per week.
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
	a.warned(r, strings.Join(lines, "\n\n"))
}

// named returns the quoted session title, or fallback if untitled.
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

// detach unregisters a client watcher, withdraws prompts that no remaining watcher can answer, and schedules idle release once empty.
func (a *Agent) detach(r *run, client string) {
	if client == "" {
		client = "-"
	}
	r.mu.Lock()
	closed := false
	if r.life.clients[client]--; r.life.clients[client] <= 0 {
		delete(r.life.clients, client)
		r.openings.leave(client, time.Now())
		closed = true
	}
	// A window that closed its last view of the session while it stays connected releases the session's run (parting.go).
	if closed {
		defer a.viewClosed(r, client)
	}
	a.stir()
	a.withdrawUndeliverableQuestionsLocked(r)
	id := r.sessionID()
	if len(r.life.clients) == 0 {
		r.life.left, r.life.leftAt = client, time.Now()
		a.park(r, a.config.GetDuration(sessionsconfig.KeptAfterWindow))
		// A window that vanished without closing the session ends it after the profile's grace unless one comes back (closes.go).
		a.armOrphan(r)
	}
	r.mu.Unlock()
	if a.approvals != nil {
		a.approvals.WithdrawUndeliverable(id)
	}
}

// rejoining reports whether the last detached client is within the reconnection grace window. Caller holds r.mu.
func (a *Agent) rejoining(r *run) bool {
	if r.life.left == "" || len(r.life.clients) > 0 {
		return false
	}
	delay := a.config.GetDuration(sessionsconfig.KeptAfterWindow)
	return (delay <= 0 || time.Since(r.life.leftAt) < delay) && a.windowLive(r.life.left)
}

// park schedules an idle release check after duration. Caller holds r.mu.
func (a *Agent) park(r *run, after time.Duration) {
	if after <= 0 {
		return
	}
	if r.life.closing != nil {
		r.life.closing.Stop()
	}
	r.life.closing = time.AfterFunc(after, func() {
		defer a.sparedFor(r, "", "releasing an idle session")
		r.mu.Lock()
		r.life.closing = nil
		r.mu.Unlock()
		// A session whose idle summary is due when it would be released is summarized first, and the job parks it again when it ends.
		if a.idleCheck(r) {
			return
		}
		// Re-check idle conditions so subagent and background-held sessions stay open until their work finishes.
		if a.closeIdle(r) || !a.holds(r) {
			return
		}
		// Reschedule while waiting on user input so the session releases once the prompt clears.
		asking := len(a.approvals.Pending(r.sessionID())) > 0
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.life.closing == nil && len(r.life.clients) == 0 && !r.busy && (asking || r.waitsOnUser()) {
			a.park(r, after)
		}
	})
}

// shutdown finalizes and disowns all active sessions when the server stops.
func (a *Agent) shutdown() {
	// The subagents of every reply are saved with their statuses as they stand (spawntrees.go).
	a.archiveAll(a.held())
	// Sessions of interactive clients nobody closed end after the next start unless a client comes back to them (closes.go).
	a.keepOrphans(a.held())
	// Queued messages the session store never recorded are kept in files and recorded at the next start (flush.go).
	a.spoolInputs(a.held())
	// Return unclaimed background results to the ledger for the next process.
	var owed []string
	for _, r := range a.held() {
		r.mu.Lock()
		for _, q := range r.queue {
			owed = append(owed, q.delegations()...)
		}
		r.mu.Unlock()
	}
	a.mu.Lock()
	for _, kept := range a.left {
		for _, q := range kept {
			owed = append(owed, q.delegations()...)
		}
	}
	a.mu.Unlock()
	a.async.mu.Lock()
	a.async.returned = append(a.async.returned, owed...)
	a.async.mu.Unlock()
	a.async.returning()
	store, err := a.store()
	if err != nil {
		return
	}
	a.mu.Lock()
	ids := slices.Collect(maps.Keys(a.runs))
	a.mu.Unlock()
	ctx := context.Background()
	// Each session's finalize hooks are bounded on their own, so ending the sessions together keeps one slow plugin from spending the
	// shutdown grace of every session after it.
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() {
			// A panic while ending one session is logged, and the session is still released for the next process (crash.go).
			func() {
				defer spared("ending a session as icebath stops")
				// Every reply has ended by now, so extension cards still waiting for one are written (extended.go).
				if r := a.here(id); r != nil {
					a.keepCards(ctx, store, r)
				}
				unheard(id, a.endSession(ctx, id, finalShutdown, ""))
			}()
			if err := store.Disown(ctx, id); err != nil {
				log.Debug().Str("session", id).Err(err).Msg("Failed to release session ownership")
			}
		})
	}
	wg.Wait()
	// Editor sessions nobody is left in are ended, so they do not stay open for good (left.go).
	a.endEditors(ids)
}

// recordRoute persists the active route in the session record when it differs from the cached key.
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
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Failed to record session route")
		// Clear cache so the next step retries the write.
		r.mu.Lock()
		if r.life.route == key {
			r.life.route = ""
		}
		r.mu.Unlock()
	}
}

// recordKey encodes route fields into a comparable cache key.
func recordKey(named, account, model, address, effort, speed, from string) string {
	return strings.Join([]string{named, account, model, address, effort, speed, from}, "\x00")
}

// recordedRoute returns the route key currently stored on session.
func recordedRoute(session *sessionsv1.Session) string {
	return recordKey(session.GetProvider(), session.GetAccount(), session.GetModel(), session.GetBaseUrl(), session.GetEffort(),
		session.GetSpeed(), session.GetRouteFrom())
}

// storedPick returns the stored chosen route or model lock when session overrides do not specify a model.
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

// divert writes halted-store messages to a per-session set-aside file and notifies the session once.
func (a *Agent) divert(r *run, err error, message *sessionsv1.Message) error {
	if !errors.Is(err, sessions.ErrHalted) {
		return err
	}
	// Read session ID before acquiring Sessions.Writing to avoid locking order issues.
	id := r.sessionID()
	if strings.TrimSpace(id) == "" {
		return err
	}
	path, divertErr := func() (string, error) {
		// Serialize with session deletion so the file is not orphaned.
		defer a.sessions.Writing()()
		// Halted stores still serve reads, so save the message on other read errors.
		if store, err := a.store(); err == nil {
			if _, err := store.Get(a.ctx, id); errors.Is(err, sessions.ErrNotFound) {
				return "", errors.New("The session was deleted, so its messages were not preserved.")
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
		a.warned(r, err.Error()+"\n\nThis session's messages are saved to "+path+" until the database is fixed.")
	}
	return nil
}

// continueInbox turns a finished inbox run into a chat of the client writing to it and returns the session as it is now, on the
// surface of the client kind the writer's window declared. Two first writes at once both proceed: the second finds the surface already
// moved.
func (a *Agent) continueInbox(ctx context.Context, store sessions.Store, session *sessionsv1.Session, window string) (*sessionsv1.Session,
	error) {
	if a.sessions == nil || session.GetSource() != sessions.SourceCron || sessions.Surface(session) != sessions.SourceCron {
		return session, nil
	}
	filed, err := a.sessions.Inboxed(ctx, a.config.In(session.GetProfile()), session.GetId())
	if err != nil || !filed {
		return session, nil
	}
	held := a.here(session.GetId())
	if held != nil {
		held.mu.Lock()
		running := held.busy
		held.mu.Unlock()
		if running {
			return nil, connect.NewError(connect.CodeFailedPrecondition, sessions.ErrInboxRunning.Error())
		}
	}
	// The chat takes the surface of the client that continues it, by what its window declared, as SessionService.Create stamps a
	// session it makes. A caller with no window declared no kind and gets the unstated surface.
	surf := a.caller(ctx, "").Stamp()
	if _, err := sessions.ContinueInbox(ctx, store, session, surf); err != nil {
		return nil, err
	}
	// A run this process still holds from the scheduled reply serves the chat from now on: it takes the client's surface, and a window
	// that continues it holds it, as a window that opened a new session would.
	if held != nil {
		held.mu.Lock()
		held.moves++
		held.surface = surf
		claimed := window != "" && held.holder == ""
		if claimed {
			held.holder, held.life.gone = window, ""
		}
		held.mu.Unlock()
		if claimed {
			a.stir()
		}
	}
	return store.Get(ctx, session.GetId())
}
