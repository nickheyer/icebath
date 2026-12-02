package turns

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// How the replies of rooms are run
const (
	// Rooms worked on at once
	workers = 4
	// How long between two looks at the rooms: while nothing goes on, and while a room is worked on
	idlePoll   = 5 * time.Second
	activePoll = 250 * time.Millisecond
	// Wait before a room whose reply could not be started is tried again, doubled each time up to the most
	routeBackoff     = time.Second
	routeBackoffMost = 30 * time.Second
	// Times a run elsewhere is asked to stop before its task is left for the next look, and times a stop is tried again on a reply that
	// changed first
	stopTries = 8
	// Times a write fenced on the log is tried again once the log moved on first
	appendTries = 3
	// How long a lost reply waits for a record of its run before it is put off
	lostGrace = 60 * time.Second
	// Most characters kept of why a reply failed, and of why one that could not be started waits
	maxError  = 4096
	maxReason = 1000
	// Tries of a reply cut off as the icebath that ran it went away after which it is put off for the person rather than started again,
	// so a reply that takes its icebath down with it does not do so for ever
	cutTries = 3
	// How often what the rooms keep is tidied: disbanded rooms and ended replies past their time, and files nothing lists any more
	upkeepEvery = time.Hour
	// How long no reply of a profile is started once its folder was asked to move or go, as long as the runner host lets go of its
	// schedules for
	profileHold = time.Minute
	// Longest a stop of a profile waits for its replies to be back in the queue, and longest icebath waits, as it stops, for the rooms
	// worked on to be let go
	stopWait  = 30 * time.Second
	closeWait = 10 * time.Second
)

// Why this icebath stops a run of a member itself, as the run records it
const (
	stopWhy  = "The work of the room was stopped."
	goneWhy  = "The reply was let go in its room."
	lostWhy  = "Another icebath runs the replies of the room now, so this reply was stopped here."
	movedWhy = "The folder of the member's profile moves or goes, so the reply was stopped and waits its turn again."
	shutWhy  = "icebath stopped, so the reply was stopped and waits its turn again."
	downWhy  = "The rooms were taken down in this icebath, so the reply was stopped and waits its turn again."
)

// Why the replies of the rooms can't run again in this icebath once their runtime closed
var errClosed = errors.New("The runtime of the rooms closed in this icebath, so it runs no reply until icebath starts again.")

// What runs the replies of the rooms this installation hosts: while icebath runs it looks at the rooms that have something to do,
// writes how the replies that ended came out, queues the next one, and has it answered in a hidden session of its member's profile.
// Every icebath of this computer runs one over the same file, the lease of a room deciding which of them runs its replies
type Runtime struct {
	config *config.Config
	store  *room.Store
	host   *runner.Runner
	shells *terminal.Terminal
	gate   *approvals.Approvals
	fire   *hooks.Hooks
	// Peers of the profiles of this computer, through which a member of another icebath is seated again; nil where there are none
	peers *peers.Peers
	// Id of this run of icebath, which the leases it takes and the replies it starts carry
	process string
	// When this run of icebath began, which tells a stall noted before it from one it noted itself
	born time.Time
	// Wakes the look at the rooms before its time, and ends it as the runtime closes
	wake chan struct{}
	quit chan struct{}
	// The look at the rooms and the workers, which Close waits for
	group sync.WaitGroup

	mu sync.Mutex
	// Context of the host, which ends as icebath stops; nil until the host started the runtime
	ctx context.Context
	// icebath stops, so nothing new is started
	closing bool
	// Rooms a worker works on now
	working map[string]bool
	// Replies running in this icebath, by the origin of their runs
	attempts map[string]*attempt
	// Generation of the lease each room was last looked over under for replies an earlier holder left running
	recovered map[string]int64
	// Rooms not looked at again before a time, which a wake forgets, and how often the rooms were woken
	later map[string]time.Time
	wakes int64
	// Wait before the next try at starting a reply of a room, by room
	backoff map[string]delay
	// Profiles whose replies are not started before a time, their folder about to move or go
	held map[string]time.Time
	// One preparation of a room at a time in this icebath, by room
	gates map[string]*sync.Mutex
	// Events of one discussion the index was last asked to hold
	widened int64
	// When what the rooms keep was last tidied, and where the last look started among the rooms that had something to do
	tidied time.Time
	cursor int
	// How long between two looks while nothing goes on, how long a lost reply waits for a record of its run, and how long no reply of a
	// profile whose folder moves is started: idlePoll, lostGrace and profileHold, each a field so a test of the runtime need not wait them
	// out
	idle, grace, holdFor time.Duration
}

func New(cfg *config.Config, store *room.Store, host *runner.Runner, shells *terminal.Terminal, gate *approvals.Approvals,
	fire *hooks.Hooks, pe *peers.Peers) *Runtime {
	return &Runtime{config: cfg, store: store, host: host, shells: shells, gate: gate, fire: fire, peers: pe,
		process: room.NewProcess(), born: time.Now(), wake: make(chan struct{}, 1), quit: make(chan struct{}), working: map[string]bool{},
		attempts: map[string]*attempt{}, recovered: map[string]int64{}, later: map[string]time.Time{}, backoff: map[string]delay{},
		held: map[string]time.Time{}, gates: map[string]*sync.Mutex{}, idle: idlePoll, grace: lostGrace, holdFor: profileHold}
}

// The source of the runs members answer in
func (r *Runtime) Sources() []runner.Source {
	return []runner.Source{{Name: room.Source, Title: "Rooms"}}
}

// The replies of the rooms as a service of this icebath
func (r *Runtime) Service() runner.Service {
	return runner.Service{Name: "rooms", Title: "Rooms", About: "Runs the replies of the members of the rooms this icebath hosts",
		Limit: closeWait + time.Second}
}

// Looks at the rooms while the service runs, until the context ends: at once, then every poll, sooner when woken. As the service stops
// the replies running here stop and wait their turn again, and every room worked on is let go
func (r *Runtime) Start(ctx context.Context, _ *runner.Runner) error {
	r.mu.Lock()
	if r.closing {
		r.mu.Unlock()
		return runner.Down(errClosed)
	}
	r.ctx = ctx
	r.group.Add(1)
	r.mu.Unlock()
	r.loop(ctx)
	if ctx.Err() == nil {
		// The runtime closed under it, which lets the rooms go itself, and it can't look at them again in this icebath
		return runner.Down(errClosed)
	}
	why := downWhy
	if errors.Is(context.Cause(ctx), runner.ErrShutdown) {
		why = shutWhy
	}
	return r.wind(why, r.unworked())
}

// Looks at the rooms now rather than at the next poll, those put off for a while too
func (r *Runtime) Wake() {
	r.mu.Lock()
	r.wakes++
	clear(r.later)
	r.mu.Unlock()
	r.signal()
}

// Has the look at the rooms go now
func (r *Runtime) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Whether icebath stops, so nothing new is started
func (r *Runtime) stopping() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closing || r.ctx != nil && r.ctx.Err() != nil
}

// The look at the rooms: the index made as wide as the settings ask and what the rooms keep tidied before the first look, so a file a
// reply is owed is held again before any room is prepared; then one look after another
func (r *Runtime) loop(ctx context.Context) {
	defer r.group.Done()
	if _, err := r.limits(ctx); err != nil {
		r.troubled(ctx, err, "The rooms could not be readied for the discussions the settings allow, which is tried again as a room is prepared")
	}
	for {
		r.upkeep(ctx)
		r.pass(ctx)
		timer := time.NewTimer(r.period())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-r.quit:
			timer.Stop()
			return
		case <-r.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// How long until the next look at the rooms: the active poll while a room is worked on, else the idle one, and no longer than until
// a room put off is due again
func (r *Runtime) period() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	period := r.idle
	if len(r.working) > 0 {
		period = activePoll
	}
	for _, at := range r.later {
		if wait := time.Until(at); wait > 0 {
			period = min(period, max(wait, activePoll))
		}
	}
	return period
}

// One look at the rooms: each room that has something to do and no worker gets one, four at once, starting a room further each look
// so none waits behind the others for ever. A room put off is passed over until its time, and one whose preparation stalled while
// this icebath ran is left alone until the person moves it on, unless a reply of it waits to be run, stopped or found
func (r *Runtime) pass(ctx context.Context) {
	if r.stopping() {
		return
	}
	due, err := r.store.Due(ctx)
	if err != nil {
		r.troubled(ctx, err, "The rooms that have something to do could not be listed")
		return
	}
	if len(due) == 0 {
		return
	}
	standings, err := r.store.Standings(ctx)
	if err != nil {
		r.troubled(ctx, err, "How the work of the rooms stands could not be read")
		return
	}
	r.mu.Lock()
	start := r.cursor % len(due)
	r.cursor = start + 1
	for id, at := range r.later {
		if !at.After(time.Now()) {
			delete(r.later, id)
		}
	}
	r.mu.Unlock()
	for i := range due {
		binding := due[(start+i)%len(due)]
		standing := standings[binding.Room]
		if standing.Stalled && !r.revive(ctx, binding.Room) && standing.Counts[room.Queued]+standing.Counts[room.Running]+
			standing.Counts[room.Stopping]+standing.Counts[room.Indeterminate] == 0 {
			continue
		}
		if !r.claim(binding.Room) {
			continue
		}
		go r.work(binding)
	}
}

// Forgets the stall of a room that stalled before this icebath started, so an icebath started since tries its preparation afresh,
// once; false for a stall noted since, which holds until the person moves the room on
func (r *Runtime) revive(ctx context.Context, id string) bool {
	stall, err := r.store.Stalled(ctx, id)
	if err != nil || !stall.Stalled || !stall.At.Before(r.born) {
		return false
	}
	if err := r.store.Unstall(ctx, id); err != nil {
		r.troubled(ctx, err, "The stall of a room noted before icebath started could not be forgotten")
		return false
	}
	log.Info().Str("room", id).Str("error", stall.Error).Msg("A room that stalled before icebath started is prepared afresh")
	return true
}

// Takes the room for a worker: false when one works on it already, as many rooms are worked on as may be, the room is put off, or
// icebath stops
func (r *Runtime) claim(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing || r.working[id] || len(r.working) >= workers || r.later[id].After(time.Now()) {
		return false
	}
	delete(r.later, id)
	r.working[id] = true
	r.group.Add(1)
	return true
}

// How often the rooms were woken so far, by which a worker tells that something of its room may have changed under its last round
func (r *Runtime) woken() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.wakes
}

// Lets the room go once its worker ended, not to be looked at again before the time given when one is. The rooms are looked at now
// when another room waited for the place, or when the rooms were woken since the worker last looked at its own, which then is not
// put off either
func (r *Runtime) leave(id string, until time.Time, seen int64) {
	r.mu.Lock()
	again := len(r.working) >= workers || r.wakes != seen
	delete(r.working, id)
	if !until.IsZero() && r.wakes == seen {
		r.later[id] = until
	}
	r.mu.Unlock()
	if again {
		r.signal()
	}
	r.group.Done()
}

// Tidies what the rooms keep, as icebath starts and every hour after: disbanded rooms past their time, files a reply is still owed
// held on and those of messages never written let go, files past their time and bytes nothing lists removed, and the replies of each
// room that ended long ago
func (r *Runtime) upkeep(ctx context.Context) {
	r.mu.Lock()
	due := r.tidied.IsZero() || time.Since(r.tidied) >= upkeepEvery
	if due {
		r.tidied = time.Now()
	}
	r.mu.Unlock()
	if !due || r.stopping() {
		return
	}
	if gone, err := r.store.Prune(ctx); err != nil {
		r.troubled(ctx, err, "The disbanded rooms past their time could not be removed")
	} else if gone > 0 {
		log.Info().Int("rooms", gone).Msg("Removed the logs of disbanded rooms past their time")
	}
	if changed, err := r.store.Reconcile(ctx); err != nil {
		r.troubled(ctx, err, "The files of the rooms could not be matched with the messages that list them")
	} else if changed > 0 {
		log.Debug().Int("files", changed).Msg("Matched the files of the rooms with the messages that list them")
	}
	if gone, err := r.store.Sweep(ctx); err != nil {
		r.troubled(ctx, err, "The files of the rooms past their time could not be removed")
	} else if gone > 0 {
		log.Debug().Int("files", gone).Msg("Removed files of the rooms past their time")
	}
	if gone, err := r.store.PruneGuests(ctx); err != nil {
		r.troubled(ctx, err, "The replies answered for rooms of other icebaths past their time could not be removed")
	} else if gone > 0 {
		log.Debug().Int("replies", gone).Msg("Removed replies answered for rooms of other icebaths past their time")
	}
	if gone, err := r.store.SweepGuests(ctx); err != nil {
		r.troubled(ctx, err, "The files held for rooms of other icebaths past their time could not be removed")
	} else if gone > 0 {
		log.Debug().Int("files", gone).Msg("Removed files held for rooms of other icebaths past their time")
	}
	if gone, err := r.store.PruneReplicas(ctx); err != nil {
		r.troubled(ctx, err, "The copies of rooms disbanded at their home could not be removed")
	} else if gone > 0 {
		log.Info().Int("rooms", gone).Msg("Removed the copies of rooms disbanded at their home")
	}
	hosted, err := r.store.Hosted(ctx)
	if err != nil {
		r.troubled(ctx, err, "The rooms could not be listed to remove the replies that ended long ago")
		return
	}
	for _, binding := range hosted {
		if gone, err := r.store.PruneTasks(ctx, binding.Room); err != nil {
			r.troubled(ctx, err, "The replies of a room that ended long ago could not be removed")
		} else if gone > 0 {
			log.Debug().Str("room", binding.Room).Int("replies", gone).Msg("Removed replies of a room that ended long ago")
		}
	}
}

// Writes that something of the rooms failed, unless it failed because icebath stops
func (r *Runtime) troubled(ctx context.Context, err error, what string) {
	if ctx.Err() != nil || errors.Is(err, room.ErrClosed) || errors.Is(err, context.Canceled) {
		return
	}
	log.Warn().Err(err).Msg(what)
}

// The lock of the preparations of the room in this icebath
func (r *Runtime) gateOf(id string) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	lock := r.gates[id]
	if lock == nil {
		lock = &sync.Mutex{}
		r.gates[id] = lock
	}
	return lock
}

// Stops the replies of members of the profile running in this icebath before its folder moves or goes, each put back in the queue
// by the worker of its room, and starts none of the profile for a while: a renamed profile is seated under its new name by then, and
// a reply that waited is started under it
func (r *Runtime) Stop(profile string) error {
	r.hold(profile)
	held := r.running(func(a *attempt) bool { return !a.remote && a.member.Profile == profile })
	for _, a := range held {
		a.halt(movedWhy)
	}
	if !settled(held, stopWait) {
		log.Warn().Str("profile", profile).Msg("Replies of members of rooms did not stop in time as their profile's folder moved or went")
		return errors.New("Replies of members of rooms were still running as the folder of their profile moved or went. They are put " +
			"back in the queue once they stopped.")
	}
	return nil
}

// Has no reply of the profile started for a while
func (r *Runtime) hold(profile string) {
	r.mu.Lock()
	r.held[profile] = time.Now().Add(r.holdFor)
	r.mu.Unlock()
}

// Replies running in this icebath that the test picks, every one when it is nil
func (r *Runtime) running(pick func(a *attempt) bool) []*attempt {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*attempt
	for _, a := range r.attempts {
		if pick == nil || pick(a) {
			out = append(out, a)
		}
	}
	return out
}

// Waits until nothing more is done for the replies, at most the time given; false when one was still worked on by then
func settled(held []*attempt, wait time.Duration) bool {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for _, a := range held {
		select {
		case <-a.done:
		case <-deadline.C:
			return false
		}
	}
	return true
}

// Stops looking at the rooms as icebath stops, and lets every room go as wind does
func (r *Runtime) Close() error {
	r.mu.Lock()
	first := !r.closing
	r.closing = true
	r.mu.Unlock()
	if first {
		close(r.quit)
	}
	// Nothing is added to the group once the runtime closes, so it is waited for whole: the look at the rooms and every worker
	ended := make(chan struct{})
	go func() {
		r.group.Wait()
		close(ended)
	}()
	return r.wind(shutWhy, ended)
}

// Closed once no room is worked on here any more, or the time a stop waits for the workers passed
func (r *Runtime) unworked() <-chan struct{} {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for deadline := time.Now().Add(closeWait); time.Now().Before(deadline); time.Sleep(workedPoll) {
			r.mu.Lock()
			idle := len(r.working) == 0
			r.mu.Unlock()
			if idle {
				return
			}
		}
	}()
	return ended
}

// How often a stop of the service looks whether the workers of the rooms ended
const workedPoll = 50 * time.Millisecond

// Lets the rooms worked on here go once the look at them ended: the replies still running here are stopped saying why and put back in
// the queue by the workers of their rooms, each of which lets the lease of its room go as it ends, which closes ended. A room whose worker
// did not end in time has its reply put back and its lease let go here; a lease that could not be let go runs out by itself
func (r *Runtime) wind(why string, ended <-chan struct{}) error {
	for _, a := range r.running(nil) {
		a.halt(why)
	}
	select {
	case <-ended:
		return nil
	case <-time.After(closeWait):
	}
	var errs []error
	for _, a := range r.running(nil) {
		// A reply of a member of another icebath goes on there, for whoever holds the room next to find by its receipt
		if !a.abandon() || a.remote {
			continue
		}
		if _, err := r.store.RequeueRunning(context.Background(), a.try); err != nil && !moved(err) {
			errs = append(errs, err)
			continue
		}
		if err := r.store.Release(context.Background(), a.try.Lease); err != nil && !moved(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
