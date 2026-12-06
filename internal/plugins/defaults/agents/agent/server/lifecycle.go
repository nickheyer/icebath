package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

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

// Text of the note a turn cut short when its process stopped is picked up again with
const resumedNote = "[System note: Your previous turn was interrupted mid-run when icebath stopped. Continue it from where it left off.]"

// Reasons the hooks of on_session_finalize hear for a session this process lets go of without ending it, and for one it lets go of as it
// shuts down
const (
	finalClosed   = "closed"
	finalShutdown = "shutdown"
)

// The windows that reach this server, as the agent reads them
type Windows interface {
	// Whether the window of the id still reaches the server
	Live(id string) bool
	// Has fn told of each window once it is gone
	OnGone(fn func(id string))
}

// Hands the agent the windows that reach its server, so a session a gone window held goes to the next window that writes it
func (a *Agent) Attended(windows *server.Windows) {
	if windows == nil {
		return
	}
	a.mu.Lock()
	a.life.windows = windows
	a.mu.Unlock()
	windows.OnGone(a.windowGone)
}

// What the agent keeps of the sessions it runs besides their runs: the turns running now, one turn at a time for each session, the
// compressions running, and the windows that reach its server
type agentLife struct {
	turns map[string]time.Time
	// When the low disk question was last put to a window
	advised time.Time
	// One turn at a time for each session id in this process, whatever run the turn is of
	gates turnGates
	// Sessions a compression runs for now, one at a time for each
	compressing map[string]bool
	// Windows that reach the server. nil until handed over
	windows Windows
	// Whether an act on the profile's folder is under way, during which no session of it is taken. nil until handed over
	halted func(profile string) bool
	// Taking a session and giving it up in the store, one at a time for each session id
	owning keyedLocks
	// Sessions being taken now, counted by profile, which stopping a profile waits for. Under the agent's lock
	taking map[string]int
	// adopted maps each profile to the sentence reporting that the search for the first provider with credentials added a provider to the
	// profile while a window without a session read the new session settings. The sentence is shown in the profile's next new session
	adopted map[string]string
	// Sessions of subagents whose task holds their run, marked before the run is made and cleared as the task lets it go, so the run is never
	// let go of to make room or after a grace meanwhile. Under the agent's lock
	subagents map[string]bool
	// remains has, by session, the details each run released without its session ending left of itself, until the session's next run here
	// takes them back (revive) or the session is deleted. Under the agent's lock
	remains map[string]runRemains
}

// Marks the session as a subagent's whose task holds its run, or clears the mark
func (a *Agent) subagentOf(session string, held bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if held {
		a.life.subagents[session] = true
		return
	}
	delete(a.life.subagents, session)
}

// Hands the agent the test of a profile an act is moving or removing now, so no session of it is taken meanwhile
func (a *Agent) Halting(halted func(profile string) bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.life.halted = halted
}

// One holder at a time for each key
type keyedLocks struct {
	mu   sync.Mutex
	held map[string]*keyedLock
}

type keyedLock struct {
	sync.Mutex
	users int
}

// Waits for the key and holds it. What lets it go
func (k *keyedLocks) lock(key string) func() {
	k.mu.Lock()
	if k.held == nil {
		k.held = map[string]*keyedLock{}
	}
	l := k.held[key]
	if l == nil {
		l = &keyedLock{}
		k.held[key] = l
	}
	l.users++
	k.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		k.mu.Lock()
		if l.users--; l.users == 0 {
			delete(k.held, key)
		}
		k.mu.Unlock()
	}
}

func newAgentLife() *agentLife {
	return &agentLife{turns: map[string]time.Time{}, compressing: map[string]bool{}, adopted: map[string]string{}, subagents: map[string]bool{},
		taking: map[string]int{}, remains: map[string]runRemains{}}
}

// One turn at a time for each session id in this process, whatever run the turn is of: a run made for a session whose earlier run still
// ends its turn waits for that turn before its own
type turnGates struct {
	mu   sync.Mutex
	held map[string]chan struct{}
}

// Waits until no turn of the session runs in this process and holds the gate for the turn about to. What lets it go, once
func (g *turnGates) enter(ctx context.Context, id string) (func(), error) {
	for {
		g.mu.Lock()
		if g.held == nil {
			g.held = map[string]chan struct{}{}
		}
		busy, taken := g.held[id]
		if !taken {
			done := make(chan struct{})
			g.held[id] = done
			g.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					g.mu.Lock()
					if g.held[id] == done {
						delete(g.held, id)
					}
					g.mu.Unlock()
					close(done)
				})
			}, nil
		}
		g.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Waits until no turn of the session runs in this process
func (g *turnGates) idle(ctx context.Context, id string) error {
	g.mu.Lock()
	busy, taken := g.held[id]
	g.mu.Unlock()
	if !taken {
		return nil
	}
	select {
	case <-busy:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Takes the session's compression for this process, false while another compression of it runs here. What lets it go
func (a *Agent) compressionOf(id string) (func(), bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.life.compressing[id] {
		return nil, false
	}
	a.life.compressing[id] = true
	return func() {
		a.mu.Lock()
		delete(a.life.compressing, id)
		a.mu.Unlock()
	}, true
}

// What a session holds besides its turn: the windows watching it, when it last did anything, and the timer that lets it go once no window
// watches
type runLife struct {
	clients map[string]int
	active  time.Time
	closing *time.Timer
	// Route the session's record holds, as recordKey tells it, empty when it is not known
	route string
	// Admission of a turn cut short that runs again as the next turn, and of the one picked up from the moment it is until its turn ends, so
	// it is never picked up twice
	resumed, resuming string
	// Model title to write once the turn ends, when it would share the turn's own local server
	title func()
	// Messages the store refused are kept in a file of their own, which the session was told of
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

// Key of this process among the processes of the settings folder, empty when it has none
func (a *Agent) processKey() string {
	return a.sessions.Key()
}

// Refusal of a session too long to be run again, as the settings bound it
func (a *Agent) fits(session *sessionsv1.Session) error {
	if limit := int64(a.config.GetInt(sessionsconfig.MaxResumeMessages)); limit > 0 && session.GetMessages() > limit {
		return sessions.TooLong(session.GetMessages(), limit)
	}
	return nil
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
	// Taking the session never interleaves with a run of it being given up, which would give up the new run's session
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
	// The record as it stands once owned, its settings fixed when it first runs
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
		// A session run again ends again, as its hooks know it
		delete(a.ended, id)
		r = &run{profile: session.GetProfile(), watchers: map[chan *agentv1.WatchResponse]*backlog{},
			life: runLife{active: time.Now(), route: recordedRoute(session)}, oneshot: session.GetSource() == oneshotSource,
			delegated: session.GetRelation() == sessions.RelationSubagent,
			client:    storedClient(session), overrides: sessions.OverridesOf(session), skills: storedSkills(session), shown: shown, stir: a.stir,
			surface: surfaceOf(session), title: session.GetTitle(), notices: notices, known: session}
		r.session.Store(&id)
		// The details that the session's earlier run here left when it was released come back with the new run
		a.revive(r, id)
		// Checkpoints put back in its folder since it last did anything are told its agent at its next turn
		r.restored = time.Now()
		if updated := session.GetUpdated(); updated != nil {
			r.restored = updated.AsTime()
		}
		// The accounts the session is on are its record's, also those another process put it on before this one took it over
		r.seat = a.seatOf(store, session, r.sessionID)
		a.runs[id] = r
	}
	a.mu.Unlock()
	// The run is registered, so a letting go of an earlier run of the session now sees it and keeps the session
	unlock()
	if !made {
		return r, false, nil
	}
	// An act on the profile that began while the run was made may have stopped the profile's runs before this one was among them, so the
	// run is let go of again here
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
	// A goal parked on something that runs on its own is watched again, so the agent goes on once it is over
	if g := goalOf(session); g != nil && g.Status == agentconfig.GoalActive && g.parked() {
		a.watchGoal(r)
	}
	if a.approvals.Restore(id, session.GetYolo()) {
		a.tell(r, "⚠ "+approvals.SkipKept())
	}
	if said != "" {
		a.tell(r, "✓ "+said)
	}
	// What the user sent the session before this process last let go of it waits in its queue again, what a process that is gone left
	// for its turns is taken up, and a model picked for one reply whose reply a restart cut gives way to what the session held before
	a.pickUp(a.ctx, store, r)
	a.aside(func() { a.async.pending(r) })
	a.adoptWaits(r.profileName(), id)
	a.uncut(a.ctx, r)
	a.stir()
	a.evict(r)
	return r, true, nil
}

// Counts one taking of a session of the profile as over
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

// Run of the session the record just read is of, taken for this process as take takes it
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

// Window that holds the session in this process, such as the one a sudo password of its commands is asked of. Empty when this process
// runs no run of it or the server itself holds it
func (a *Agent) HeldBy(session string) string {
	if r := a.here(session); r != nil {
		return r.heldBy()
	}
	return ""
}

// Surface that has the session now, the one that made it when none took it up since
func surfaceOf(session *sessionsv1.Session) string {
	return sessions.Surface(session)
}

// Whether a session the surface has is one a window left behind: one the app or the command line has
func leftBehind(surface string) bool {
	switch surface {
	case "tui", "cli", "":
		return true
	}
	return false
}

// Whether the window of the id still reaches this server. A window this process can't tell of counts as live
func (a *Agent) windowLive(id string) bool {
	a.mu.Lock()
	windows := a.life.windows
	a.mu.Unlock()
	return windows == nil || windows.Live(id)
}

// Refusal of a write of the session by the window of the request through another service, as gate would refuse it, without taking the
// session: a session this process does not run is left to the store's owner check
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

// Whether the window of the request may write the session the run is of, as gate would let it; r.mu held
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
	// A run's lock is never taken under the agent's, which a turn starting takes under its run's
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
		r.idled, r.idledSeq = true, r.seq
	}
	a.mu.Unlock()
	r.mu.Unlock()
	if dropped {
		a.closed(r, id, "")
	}
	return dropped
}

// Lets go of the session: its run is dropped and its turn stopped, its conversation ends in the store for the boundary reason given, none
// ending nothing, and once its turn is over the session is given up, so another process may run it
func (a *Agent) close(r *run, reason string) {
	id := r.sessionID()
	a.mu.Lock()
	dropped := a.drop(r)
	a.mu.Unlock()
	if dropped {
		a.closed(r, id, reason)
	}
}

// Drops the run from those this process runs, a.mu held. Whether it was among them under its id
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

// Takes what was queued on a run let go of a moment before on to the session's next run, in the background, r.mu held. Nothing moves while
// icebath shuts down, as the store keeps each message for the process that takes the session next
func (a *Agent) carryQueue(r *run) {
	if len(r.queue) == 0 || a.ctx.Err() != nil {
		return
	}
	// What was sent after the run was let go of for want of work goes on in the session's next run, never held there. Leave keeps the rest
	if r.idled {
		for i := range r.queue {
			if r.queue[i].seq > r.idledSeq {
				r.queue[i].idle = true
			}
		}
	}
	a.aside(func() { a.handOn(r) })
}

// Moves what waits in the queue of the run let go of to the session's next run, so each message runs once wherever it runs: once the run's
// admission writes are made, a message the store keeps goes under its record, and one whose record the store refused, as the session was
// given up first, is recorded again where it goes. What was sent after a run was let go of for want of work goes in its turn in the session
// taken up again at once. The rest is kept until the session is run again, as leave keeps what a closed session was sent
func (a *Agent) handOn(r *run) {
	if err := r.ledger.settled(context.WithoutCancel(a.ctx)); err != nil {
		return
	}
	id := r.sessionID()
	var stored map[string]bool
	if store, err := a.store(); err == nil {
		if pending, err := store.Pending(a.ctx, id); err == nil {
			stored = map[string]bool{}
			for _, admission := range pending {
				stored[admission.GetId()] = true
			}
		}
	}
	r.mu.Lock()
	if len(r.queue) == 0 {
		r.mu.Unlock()
		return
	}
	// Without a reading of the store every message keeps its record, so none is ever run twice
	if stored != nil {
		for i := range r.queue {
			if q := &r.queue[i]; q.admission != "" && !stored[q.admission] {
				q.admission, q.carried = "", true
			}
		}
	}
	var kept []queued
	r.queue = slices.DeleteFunc(r.queue, func(q queued) bool {
		if q.idle {
			kept = append(kept, q)
		}
		return q.idle
	})
	// The rest is kept as a closed session keeps what it was sent. Leave leaves what goes on now in the queue
	a.leave(r)
	r.queue = nil
	r.publishQueue()
	if len(kept) == 0 {
		r.mu.Unlock()
		return
	}
	a.mu.Lock()
	a.left[id] = append(a.left[id], kept...)
	again := a.runs[id]
	a.mu.Unlock()
	r.mu.Unlock()
	if again != nil {
		a.restoreLeft(again, nil)
		return
	}
	if _, err := a.run(id); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("A message sent while the session was being released waits until the session runs again")
	}
}

// closed does what releasing a dropped run takes besides the drop (close): it stops the run's turn, ends its watchers, keeps what the run
// leaves for the session's next run here (runRemains), and releases the session in the store once the turn is over (letGo).
func (a *Agent) closed(r *run, id, reason string) {
	// What is kept under the session's id belongs to a newer run of the session once one is made, so it is let go only while none is, in one
	// step with the taking of the session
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
	// The windows that watched the run lose its stream and open it again, which shows the session as the store keeps it, or the next run of
	// it, never a run that no longer goes on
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

// Ends the conversation of the session let go of for the reason given, none ending nothing, then gives it up once its last turn here is
// over, unless it was run again meanwhile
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
	// What the tools kept for the session's last turn is let go with it
	env := &tools.Env{Config: a.settings(r)}
	if session, err := store.Get(ctx, id); err == nil {
		env.Cwd = session.GetDirectory()
	}
	if a.contexts != nil {
		messages, _ := store.Messages(ctx, id, sessions.Model)
		a.contexts.Close(id, messages)
	}
	a.tools.Ended(env, id)
	a.sessions.Release(ctx, id)
	if err := store.Disown(ctx, id); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		log.Warn().Str("session", id).Err(err).Msg("Could not give the session up")
	}
	// The memory the session held goes back to the system once everything of it was let go of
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

// Puts the low disk question to the session's window, at most once a week from this process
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

// Title of the session in quotes, or what to call it when it has none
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
		// Sessions still run as icebath closes are given up by its shutdown, and one a live window holds stays, so what it waits on reaches
		// the user. It is let go of once that window is gone. A subagent's session is let go of by its task as it ends, and a session whose
		// background subagents still work stays for their results, its next reply parking it again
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

// A ledger makes a run's writes to the store in the order they were asked, outside the run's locks, such as its admissions or its notices.
type ledger struct {
	mu      sync.Mutex
	pending []func(ctx context.Context, store sessions.Store)
	running bool
	// Closed once the writes asked so far are made, for whoever waits on them. nil while nobody waits
	quiet chan struct{}
}

// Waits until the admission writes asked of the run so far are made
func (l *ledger) settled(ctx context.Context) error {
	l.mu.Lock()
	if !l.running {
		l.mu.Unlock()
		return nil
	}
	if l.quiet == nil {
		l.quiet = make(chan struct{})
	}
	quiet := l.quiet
	l.mu.Unlock()
	select {
	case <-quiet:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// writeAdmission writes the run's admission change after those asked before it, in the background where Close waits for it.
func (a *Agent) writeAdmission(r *run, write func(ctx context.Context, store sessions.Store)) {
	a.writeIn(&r.ledger, write, true)
}

// writeIn makes the write after every earlier write in the ledger, in the background where Close waits for it. While icebath closes, inline
// makes the writes immediately in the caller, which then has none of the run's locks, and otherwise drops them, because the caller has a
// lock that a write to the store must never be made under.
func (a *Agent) writeIn(l *ledger, write func(ctx context.Context, store sessions.Store), inline bool) {
	l.mu.Lock()
	l.pending = append(l.pending, write)
	start := !l.running
	l.running = true
	l.mu.Unlock()
	if !start {
		return
	}
	// settle ends the writes once the ledger is empty, or drops the writes left, and releases whoever waits on them
	settle := func(drop bool) bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		if drop {
			l.pending = nil
		}
		if len(l.pending) > 0 {
			return false
		}
		l.running = false
		if l.quiet != nil {
			close(l.quiet)
			l.quiet = nil
		}
		return true
	}
	drain := func() {
		for !settle(false) {
			l.mu.Lock()
			next := l.pending[0]
			l.pending = l.pending[1:]
			l.mu.Unlock()
			if store, err := a.store(); err == nil {
				next(context.WithoutCancel(a.ctx), store)
			}
		}
	}
	switch {
	case a.aside(drain):
	case inline:
		drain()
	default:
		settle(true)
	}
}

// Records the message sent to the session as an admission, so a turn cut short when its process stopped is known to the process that takes
// the session up. The id it is recorded under
func (a *Agent) admit(r *run, text string) string {
	id := "adm_" + strings.ToLower(rand.Text()[:12])
	session, created := r.sessionID(), timestamppb.Now()
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		admission := &sessionsv1.Admission{Id: id, SessionId: session, Text: text, Created: created}
		if err := store.Admit(ctx, admission); err != nil {
			log.Warn().Str("session", session).Err(err).Msg("Could not record the message sent to the session")
		}
	})
	return id
}

// Settles the record of a message that will not be sent as it was, or whose turn ended, empty for one never recorded
func (a *Agent) settleAdmission(r *run, admission string) {
	if admission == "" {
		return
	}
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		if err := store.Settle(ctx, admission); err != nil {
			log.Warn().Str("admission", admission).Err(err).Msg("Could not settle a message sent to the session")
		}
	})
}

// Refusal of a message to a session whose turn was cut short when its process stopped, until it is picked up or dropped. Read outside the
// run's lock
func (a *Agent) blocked(ctx context.Context, r *run) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	pending, err := store.Pending(ctx, r.sessionID())
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(pending, func(admission *sessionsv1.Admission) bool { return admission.GetStatus() == "unknown" }) {
		return nil
	}
	return errors.New("A reply in this session was cut off when icebath stopped, so the session waits for you. Send /continue to pick " +
		"the reply up where it stopped, or /discard to drop it.")
}

// /continue: the reply icebath was cut off in when it stopped goes on where it stopped, as it does on its own when a fresh one is taken up
func (a *Agent) Continue(ctx context.Context, id string) (string, error) {
	store, err := a.store()
	if err != nil {
		return "", err
	}
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	pending, err := store.Pending(ctx, r.sessionID())
	if err != nil {
		return "", err
	}
	for _, admission := range pending {
		if admission.GetStatus() != "unknown" {
			continue
		}
		err := a.resume(ctx, store, r, admission)
		switch {
		case errors.Is(err, errResuming):
			return "The interrupted reply is already resuming.", nil
		case err != nil:
			return "", errors.New("Couldn't resume the interrupted reply: " + strs.Sentence(err.Error()))
		}
		return "Resuming the interrupted reply.", nil
	}
	return "This session has no interrupted reply to resume.", nil
}

// Takes the session for one turn: one turn of it at a time in this process, a place under the limit of sessions working at once, and the
// admission of the message marked started. The function returned gives them back with the outcome
func (a *Agent) enter(ctx context.Context, r *run, admission string) (func(outcome string), error) {
	a.mu.Lock()
	// A subagent's turn runs inside its parent's, which already holds a place under the limit
	if limit := a.config.GetInt(sessionsconfig.MaxConcurrent); limit > 0 && len(a.life.turns) >= limit && r.child == nil {
		count := len(a.life.turns)
		a.mu.Unlock()
		a.settleAdmission(r, admission)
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
	// The turn of an earlier run of the session, one let go of while it ran, ends before this one begins
	open, err := a.life.gates.enter(ctx, id)
	if err != nil {
		leave()
		a.settleAdmission(r, admission)
		return nil, err
	}
	if admission != "" {
		a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
			if err := store.Begin(ctx, admission); err != nil {
				log.Warn().Str("session", id).Err(err).Msg("Could not mark the turn started")
			}
		})
	}
	return func(outcome string) {
		open()
		a.settleAdmission(r, admission)
		// A turn that ended well supersedes the turns cut short before it, which nothing picks up any more
		if outcome == "complete" {
			a.supersede(r, admission)
		}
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

// Settles the turns of the session cut short before the admission of the turn that just ended well, which that turn went past
func (a *Agent) supersede(r *run, admission string) {
	session := r.sessionID()
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		pending, err := store.Pending(ctx, session)
		if err != nil {
			return
		}
		var ended *sessionsv1.Admission
		for _, p := range pending {
			if p.GetId() == admission {
				ended = p
			}
		}
		for _, p := range pending {
			if p.GetStatus() != "unknown" || ended != nil && !p.GetCreated().AsTime().Before(ended.GetCreated().AsTime()) {
				continue
			}
			if err := store.Settle(ctx, p.GetId()); err != nil {
				log.Debug().Str("session", session).Err(err).Msg("Could not settle a turn a later one went past")
			}
		}
	})
}

// Work of a server as it starts: what processes that are gone left behind is taken up. Background subagents they left are told to their
// sessions, and every session whose process is gone with a message waiting or a turn cut short is taken over and picked up
func (a *Agent) serve(ctx context.Context) {
	a.aside(func() { a.async.recover(ctx) })
	store, err := a.store()
	if err != nil {
		log.Warn().Err(err).Msg("Session store unavailable")
		return
	}
	stranded, err := store.Stranded(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("Could not read the turns cut short when icebath stopped")
		return
	}
	seen := map[string]bool{}
	for _, admission := range stranded {
		// Each session is taken up in the session its conversation goes on in now
		tip, err := store.Tip(ctx, admission.GetSessionId())
		if err != nil || tip == "" {
			tip = admission.GetSessionId()
		}
		if seen[tip] {
			continue
		}
		seen[tip] = true
		session, err := store.Get(ctx, tip)
		if errors.Is(err, sessions.ErrNotFound) {
			// A session that is gone takes what was sent to it with it
			store.Settle(ctx, admission.GetId())
			continue
		}
		if err != nil {
			continue
		}
		// Another process starting now may take it first, which leaves it to that process
		if _, err := a.runOf(store, session); err != nil && !errors.As(err, new(*sessions.Elsewhere)) {
			log.Warn().Str("session", tip).Err(err).Msg("Could not take up a session whose icebath stopped")
		}
	}
}

// Picks up what waits for the turns of a session this process just took: messages that waited their turn queue again, held when they are
// no longer fresh, and a turn cut short goes on when it is fresh and the settings let it, otherwise waits for /continue
func (a *Agent) pickUp(ctx context.Context, store sessions.Store, r *run) {
	id := r.sessionID()
	pending, err := store.Pending(ctx, id)
	if err != nil {
		a.restoreLeft(r, nil)
		return
	}
	// What this process kept of the session when it let go of it comes back only while the store still waits on it, as a process that
	// took the session meanwhile may have sent it
	waiting := map[string]bool{}
	for _, admission := range pending {
		waiting[admission.GetId()] = true
	}
	a.restoreLeft(r, func(admission string) bool { return admission == "" || waiting[admission] })
	if len(pending) == 0 {
		return
	}
	r.mu.Lock()
	known := map[string]bool{}
	for _, q := range r.queue {
		known[q.admission] = true
	}
	for _, s := range r.steering {
		known[s.admission] = true
	}
	r.mu.Unlock()
	settings := a.config.In(r.profileName())
	enabled := settings.GetBool(sessionsconfig.AutoContinueEnabled)
	freshness := settings.GetDuration(sessionsconfig.AutoContinueFreshness)
	for _, admission := range pending {
		if known[admission.GetId()] {
			continue
		}
		switch admission.GetStatus() {
		case "queued":
			// A message that waited its turn is sent again, and held for the user when it is no longer fresh, never dropped
			fresh := enabled && time.Since(admission.GetCreated().AsTime()) <= freshness
			if err := a.requeue(r, admission, fresh); err != nil {
				log.Warn().Str("session", id).Err(err).Msg("Could not queue again a message sent before icebath stopped")
			}
		case "unknown":
			started := admission.GetCreated().AsTime()
			if admission.GetStarted() != nil {
				started = admission.GetStarted().AsTime()
			}
			if !enabled || time.Since(started) > freshness || admission.GetAttempts() >= int32(settings.GetInt(sessionsconfig.AutoContinueAttempts)) {
				continue
			}
			if err := a.resume(ctx, store, r, admission); err != nil {
				log.Warn().Str("session", id).Err(err).Msg("Could not resume an interrupted turn")
			}
		}
	}
}

// Runs a turn cut short again in the session: tool calls it left without results get them, a note tells the model it was interrupted, and
// the turn goes on
func (a *Agent) resume(ctx context.Context, store sessions.Store, r *run, admission *sessionsv1.Admission) error {
	r.mu.Lock()
	if r.life.resuming == admission.GetId() {
		r.mu.Unlock()
		return errResuming
	}
	r.life.resuming = admission.GetId()
	r.mu.Unlock()
	// A turn that could not be picked up may be tried again
	picked := false
	defer func() {
		if !picked {
			r.mu.Lock()
			r.life.resuming = ""
			r.mu.Unlock()
		}
	}()
	r.writing.Lock()
	messages, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		r.writing.Unlock()
		return err
	}
	var missing []*sessionsv1.Message
	if n := len(messages); n > 0 && messages[n-1].GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
		for _, call := range messages[n-1].GetToolCalls() {
			missing = append(missing, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: call.GetId(), ToolName: call.GetName(), Text: "interrupted",
				Failed: true})
		}
	}
	missing = append(missing, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: resumedNote, Display: "auto_continue"})
	if err := store.Append(ctx, r.sessionID(), missing...); err != nil {
		r.writing.Unlock()
		return err
	}
	r.mu.Lock()
	for _, m := range missing {
		r.shown = max(r.shown, m.GetId())
		r.publish(messageEvent(m))
	}
	r.mu.Unlock()
	r.writing.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.life.resumed = admission.GetId()
	r.again, picked = true, true
	if r.busy {
		return nil
	}
	return a.start(r)
}

// Refusal of a turn cut short that is being picked up already
var errResuming = errors.New("The reply that was cut off goes on already.")

// What became of a turn, as its admission is settled with
func outcome(ctx context.Context, err error) string {
	switch {
	case ctx.Err() != nil:
		return "stopped"
	case err != nil:
		return "error"
	}
	return "complete"
}

// Queues a message again that was waiting its turn when its process stopped, shown as the user typed it: sent in its turn when it is
// fresh, otherwise held for the user to send or take out
func (a *Agent) requeue(r *run, admission *sessionsv1.Admission, fresh bool) error {
	display := a.typedOf(a.ctx, r, admission.GetText())
	r.mu.Lock()
	defer r.mu.Unlock()
	r.push(queued{text: admission.GetText(), display: display, admission: admission.GetId(), ticket: a.initTurn(r, admission.GetText())})
	r.publishQueue()
	if !fresh {
		r.hold(heldStopped, "")
	}
	return a.kick(r)
}

// What the user typed of a message the agent sends the model in other words, which the queue, the transcript and the title show in its
// place: the command of a planning turn or of /init, the words spoken after a reply was cut off, the goal a kickoff points back at; empty
// for a message sent as it was typed
func (a *Agent) typedOf(ctx context.Context, r *run, text string) string {
	if typed, ok := planTyped(text); ok {
		return typed
	}
	if typed, ok := initTyped(text); ok {
		return typed
	}
	if typed, ok := strings.CutPrefix(text, speechInterrupted+"\n\n"); ok {
		return typed
	}
	if text == goalAlreadySeenKick {
		if g, err := a.loadGoal(ctx, r.sessionID()); err == nil && g != nil {
			return g.Goal
		}
	}
	return ""
}

// Gives up the sessions this process runs as the server stops, their hooks told it shuts down: none of them ends, and the next process to
// write one takes it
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

// Records the route a step of a turn really runs on, on the session's record, in one write and only when it differs from what the record
// holds: the provider, the account of it, the model, the address as the settings it was read from write it with every ${NAME} kept, the
// effort and the speed its requests ask for, and why it runs off the session's own settings. Called outside the run's lock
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

// What tells one route the session's record keeps from another: its provider, account, model, address, effort, speed and why it runs there
func recordKey(named, account, model, address, effort, speed, from string) string {
	return strings.Join([]string{named, account, model, address, effort, speed, from}, "\x00")
}

// The route the session's record holds, as recordKey tells it, so a step on the same route writes nothing
func recordedRoute(session *sessionsv1.Session) string {
	return recordKey(session.GetProvider(), session.GetAccount(), session.GetModel(), session.GetBaseUrl(), session.GetEffort(),
		session.GetSpeed(), session.GetRouteFrom())
}

// Keeps a message the store refused for good in a file of the session's own, telling the session once. The store's error otherwise. Called
// outside the run's lock
func (a *Agent) divert(r *run, err error, message *sessionsv1.Message) error {
	if !errors.Is(err, sessions.ErrHalted) {
		return err
	}
	path, divertErr := sessions.Divert(a.config.Dir(), r.sessionID(), message)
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
