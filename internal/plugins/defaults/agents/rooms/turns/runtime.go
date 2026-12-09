package turns

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/transport"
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
	// Most characters kept of why a reply failed, and of why one that could not be started waits. Every icebath that holds a copy of the
	// room refuses a longer wait reason (room.maxReason) and a reply's result past its size limit beside the reply's text, so a longer
	// failure is cut with "..." and the result marked Truncated, which the room shows
	maxError  = 4096
	maxReason = 1000
	// Tries of a reply cut off as the icebath that ran it went away after which it is put off for the user rather than started again,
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

// How the router call of a room that routes automatically runs
const (
	// Name of its helper model task, under which the settings keep its provider and its model
	routerTask = "room_router"
	// Seconds a call may go without output while its setting is unset, and the most tokens of its answer
	routerTimeout = 20
	routerTokens  = 200
	// How long the claim on the router call of one message holds: longer than any call takes, so a claim an icebath left as it went away
	// runs out and the next preparation asks again
	routerHold = 2 * time.Minute
	// Messages before the routed one the router reads at most, and the events before it they are looked for in
	routerRecent   = 5
	routerLookback = 64
)

// The registries the router call of a room runs on: the helper model tasks, the providers, the transports and the credentials
type Helpers struct {
	Tasks       *auxiliary.Registry
	Providers   *provider.Registry
	Transports  *transport.Registry
	Credentials *credentials.Registry
}

// The helper model task of the rooms: the router call that picks who answers a message that names nobody, in a room that routes
// automatically
type Router struct{}

func (Router) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: routerTask, Title: "Room routing", About: "The model that picks the members who answer a room message",
		Order: 85, Timeout: routerTimeout, Critical: true}}
}

// Why this icebath stops a run of a member itself, as the run records it
const (
	stopWhy  = "The room's work was stopped."
	goneWhy  = "The reply was let go in its room."
	lostWhy  = "Another icebath is running the room's replies now, so this reply was stopped here."
	movedWhy = "The member's profile folder is being moved or removed, so the reply was stopped and requeued."
	shutWhy  = "icebath stopped, so the reply was stopped and waits its turn again."
	downWhy  = "The rooms were taken down in this icebath, so the reply was stopped and waits its turn again."
)

// Why the replies of the rooms can't run again in this icebath once their runtime closed
var errClosed = errors.New("The rooms runtime is closed in this icebath, so replies can't run until icebath restarts.")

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
	// Peers of the profiles of this computer, through which a member of another icebath is seated again. nil where there are none
	peers *peers.Peers
	// What the router call of a room that routes automatically runs on. With no helper model tasks every member answers such a message
	helpers Helpers
	// Id of this run of icebath, which the leases it takes, the replies it starts and the router calls it claims carry
	process string
	// When this run of icebath began, which tells a stall noted before it from one it noted itself
	born time.Time
	// Wakes the look at the rooms before its time, and ends it as the runtime closes
	wake chan struct{}
	quit chan struct{}
	// The look at the rooms and the workers, which Close waits for
	group sync.WaitGroup

	mu sync.Mutex
	// Gives the process key of this icebath, empty while the process has no record. The rooms keep it as the home of the members this
	// icebath serves and of the tries it admits. nil in a runtime nobody keyed
	key func() string
	// Context of the host, which ends as icebath stops. nil until the host started the runtime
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
	// Router calls running in this icebath, by room and message, and the rooms whose message waits for a router call that another
	// icebath claimed or that could not start yet, by room. Those rooms are looked at again, as nothing in the store says they have work
	// to do, until the pick is written or the claim ran out and this icebath runs the call
	routing  map[string]bool
	unrouted map[string]room.Binding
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
	fire *hooks.Hooks, pe *peers.Peers, helpers Helpers) *Runtime {
	return &Runtime{config: cfg, store: store, host: host, shells: shells, gate: gate, fire: fire, peers: pe, helpers: helpers,
		process: room.NewProcess(), born: time.Now(), wake: make(chan struct{}, 1), quit: make(chan struct{}), working: map[string]bool{},
		attempts: map[string]*attempt{}, recovered: map[string]int64{}, later: map[string]time.Time{}, backoff: map[string]delay{},
		held: map[string]time.Time{}, gates: map[string]*sync.Mutex{}, routing: map[string]bool{}, unrouted: map[string]room.Binding{},
		idle: idlePoll, grace: lostGrace, holdFor: profileHold}
}

// Hands the runtime what gives the process key of this icebath. The rooms keep the key as the home of each member this icebath serves
// and of each try it admits, so a lost reply that no icebath can still run is told apart from one whose run may yet show
func (r *Runtime) Keyed(key func() string) {
	r.mu.Lock()
	r.key = key
	r.mu.Unlock()
}

// The source of the runs members answer in
func (r *Runtime) Sources() []runner.Source {
	return []runner.Source{{Name: room.Source, Title: "Rooms"}}
}

// The replies of the rooms as a service of this icebath
func (r *Runtime) Service() runner.Service {
	return runner.Service{Name: "rooms", Title: "Rooms", About: "Runs member replies for the rooms hosted by this icebath",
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

// Whether the look at the rooms runs in this icebath: the service started it, and neither did icebath stop it nor did the runtime
// close. Only while it runs are the seats a room gave members of other icebaths taken back
func (r *Runtime) Looking() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ctx != nil && r.ctx.Err() == nil && !r.closing
}

// The look at the rooms: the index made as wide as the settings ask and what the rooms keep tidied before the first look, so a file a
// reply is owed is held again before any room is prepared. Then one look after another, each of which also sends the grant revokes
// owed to members of other icebaths that are due, those that Disband owes and those of grants never kept as a link among them
func (r *Runtime) loop(ctx context.Context) {
	defer r.group.Done()
	if _, err := r.limits(ctx); err != nil {
		r.troubled(ctx, err, "The rooms could not be set up for the configured discussion limits. This is retried when a room is prepared")
	}
	for {
		r.upkeep(ctx)
		r.pass(ctx)
		r.revokeOwed(ctx)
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

// How long until the next look at the rooms: the active poll while a room is worked on, otherwise the idle one, and no longer than until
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

// pass checks the rooms once: each room with pending work and no worker gets a worker, four at a time, starting one room further on
// each pass so no room waits behind the others forever. A room whose message waits for a router call this icebath did not start counts
// as one with pending work. Only a room with an owner is worked on, as no one asks anything of a room no one owns: the owned rooms are
// read once some room has something to do, and with no room owned at all nothing more is read. A delayed room is skipped until its
// time, and a room with a preparation that stalled while this icebath ran is left alone until the user resumes it, unless a reply in
// that room is waiting to be run, stopped or found
func (r *Runtime) pass(ctx context.Context) {
	if r.stopping() {
		return
	}
	due, err := r.store.Due(ctx)
	if err != nil {
		r.troubled(ctx, err, "The rooms that have something to do could not be listed")
		return
	}
	r.mu.Lock()
	for _, binding := range r.unrouted {
		if !slices.ContainsFunc(due, func(listed room.Binding) bool { return listed.Room == binding.Room }) {
			due = append(due, binding)
		}
	}
	r.mu.Unlock()
	if len(due) == 0 {
		return
	}
	owned, err := r.store.Owned(ctx)
	if err != nil {
		r.troubled(ctx, err, "The rooms that have an owner could not be listed")
		return
	}
	if len(owned) == 0 {
		return
	}
	// Owned gives the ids sorted
	due = slices.DeleteFunc(due, func(binding room.Binding) bool {
		_, kept := slices.BinarySearch(owned, binding.Room)
		return !kept
	})
	if len(due) == 0 {
		return
	}
	standings, err := r.store.Standings(ctx)
	if err != nil {
		r.troubled(ctx, err, "The rooms' work status could not be read")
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
		// The worker's preparation routes the room's message again when it still waits for a router call
		r.mu.Lock()
		delete(r.unrouted, binding.Room)
		r.mu.Unlock()
		go r.work(binding)
	}
}

// Forgets the stall of a room that stalled before this icebath started, so an icebath started since tries its preparation again,
// once. false for a stall noted since, which holds until the user moves the room on
func (r *Runtime) revive(ctx context.Context, id string) bool {
	stall, err := r.store.Stalled(ctx, id)
	if err != nil || !stall.Stalled || !stall.At.Before(r.born) {
		return false
	}
	if err := r.store.Unstall(ctx, id); err != nil {
		r.troubled(ctx, err, "A room's stall from before icebath started could not be cleared")
		return false
	}
	log.Info().Str("room", id).Str("error", stall.Error).Msg("A room that stalled before icebath started is prepared again")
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
		r.troubled(ctx, err, "The room files could not be matched with their messages")
	} else if changed > 0 {
		log.Debug().Int("files", changed).Msg("Matched the room files with their messages")
	}
	if gone, err := r.store.Sweep(ctx); err != nil {
		r.troubled(ctx, err, "Expired room files could not be removed")
	} else if gone > 0 {
		log.Debug().Int("files", gone).Msg("Removed expired room files")
	}
	if gone, err := r.store.PruneGuests(ctx); err != nil {
		r.troubled(ctx, err, "Expired replies for rooms on other icebaths could not be removed")
	} else if gone > 0 {
		log.Debug().Int("replies", gone).Msg("Removed expired replies for rooms on other icebaths")
	}
	if gone, err := r.store.SweepGuests(ctx); err != nil {
		r.troubled(ctx, err, "Expired files for rooms on other icebaths could not be removed")
	} else if gone > 0 {
		log.Debug().Int("files", gone).Msg("Removed expired files for rooms on other icebaths")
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
			r.troubled(ctx, err, "A room's old finished replies could not be removed")
		} else if gone > 0 {
			log.Debug().Str("room", binding.Room).Int("replies", gone).Msg("Removed a room's old finished replies")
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

// Runs the change of the room while no preparation of the room runs in this icebath, so the change reads the work of the room as the
// last preparation left it and no reply is queued while it runs
func (r *Runtime) Edit(id string, change func() error) error {
	lock := r.gateOf(id)
	lock.Lock()
	defer lock.Unlock()
	return change()
}

// planned returns what the policy decides for the room from the snapshot, with the room settings it decided under: the roster that the
// room seated when each snapshot event was written, and the settings saved before the message of the discussion, so a change of the
// settings applies from the next message and never moves a reply planned already
func (r *Runtime) planned(ctx context.Context, found room.Room, shot room.Snapshot, limits policy.Limits) (policy.Decision,
	room.Settings, error) {
	rosters, err := r.store.Rosters(ctx, found.ID, shot.Events)
	if err != nil {
		return policy.Decision{}, room.Settings{}, err
	}
	settings, err := r.settingsAt(ctx, found.ID, shot)
	if err != nil {
		return policy.Decision{}, room.Settings{}, err
	}
	decision, err := policy.Plan(found, shot, limits, rosters, settings)
	return decision, settings, err
}

// settingsAt returns the room settings saved before the newest message of the user in the snapshot, which is the message of its
// discussion. A room that saved none before it, and a snapshot with no message, have the default settings
func (r *Runtime) settingsAt(ctx context.Context, id string, shot room.Snapshot) (room.Settings, error) {
	settings := room.Settings{Routing: room.RoutingEveryone}
	var source int64
	for _, event := range shot.Events {
		if _, ok := event.Payload.(room.Message); ok {
			source = max(source, event.Seq)
		}
	}
	if source == 0 {
		return settings, nil
	}
	payload, ok, err := r.store.LatestPayload(ctx, id, room.KindSettings, source)
	if err != nil || !ok {
		return settings, err
	}
	saved, ok := payload.(room.Settings)
	if !ok {
		return settings, errors.New("The room's settings could not be read, so the room was left alone. Save its settings again.")
	}
	return saved, nil
}

// route starts the router call that picks who answers the message of the decision, on a goroutine of its own, so no preparation and no
// request waits on a model. One call runs for a message at a time across every icebath of this computer: this one runs it only while it
// holds the claim on the message, and lets the claim go once the pick is written. A message whose call another icebath claimed, or
// that comes before the runtime started, is looked at again until its pick is written. Nothing starts once the runtime closes, as the
// next run of icebath plans the message again
func (r *Runtime) route(ctx context.Context, found room.Room, shot room.Snapshot, settings room.Settings, decision policy.Decision) {
	asked, _ := decision.Draft.Payload.(room.Routed)
	at := slices.IndexFunc(shot.Events, func(event room.Event) bool { return event.ID == asked.Discussion })
	if at < 0 {
		return
	}
	source := shot.Events[at]
	if policy.Scheduled(source.Actor) != "" {
		return
	}
	key := found.ID + "\x00" + asked.Discussion
	r.mu.Lock()
	base := r.ctx
	switch {
	case r.closing || r.routing[key]:
		// A call running here writes its pick and wakes the rooms
		r.mu.Unlock()
		return
	case base == nil || base.Err() != nil:
		r.unrouted[found.ID] = found.Binding()
		r.mu.Unlock()
		return
	}
	delete(r.unrouted, found.ID)
	r.routing[key] = true
	r.group.Add(1)
	r.mu.Unlock()
	done := func() {
		r.mu.Lock()
		delete(r.routing, key)
		r.mu.Unlock()
		r.group.Done()
	}
	claimed, err := r.store.ClaimRouter(ctx, found.ID, asked.Discussion, r.process, time.Now().Add(routerHold))
	if err != nil || !claimed {
		if err != nil {
			r.troubled(ctx, err, "A room's router call could not be claimed, so the next look at the room asks again")
		}
		r.mu.Lock()
		r.unrouted[found.ID] = found.Binding()
		r.mu.Unlock()
		done()
		return
	}
	go func() {
		defer done()
		call, cancel := context.WithCancel(base)
		defer cancel()
		// The call ends as the runtime closes, as well as when icebath stops
		go func() {
			select {
			case <-r.quit:
				cancel()
			case <-call.Done():
			}
		}()
		picked, answered := r.pick(call, found, settings, source)
		if call.Err() == nil {
			r.routed(call, found.Binding(), decision.Draft, picked, answered)
		}
		if err := r.store.ReleaseRouter(context.WithoutCancel(call), found.ID, asked.Discussion, r.process); err != nil {
			r.troubled(base, err, "A room's router claim could not be let go, so it runs out by itself")
		}
		r.Wake()
	}()
}

// pick asks the router model who answers the message: the members it names by their ids in roster order, none when it gives the message
// to every member. false when the call failed or its answer is no valid pick, which gives the message to every member, as it does in an
// icebath with no helper model tasks. The call runs as the helper model task of the rooms, under the settings of this icebath's profile,
// and reads the room, its settings, the role each member of this computer has in its profile, and the messages before this one
func (r *Runtime) pick(ctx context.Context, found room.Room, settings room.Settings, source room.Event) ([]string, bool) {
	if r.helpers.Tasks == nil {
		return nil, false
	}
	recent, err := r.recent(ctx, found.ID, source.Seq)
	if err != nil {
		r.troubled(ctx, err, "A room's recent messages could not be read for its router call, which asks without them")
	}
	roles := map[string]string{}
	for _, member := range found.Members {
		if !member.Remote() {
			roles[member.ID] = profile.ReadMeta(r.config.ProfileDir(member.Profile)).BotTitle
		}
	}
	zero := 0.0
	client := &auxiliary.Client{Tasks: r.helpers.Tasks, Config: r.config, Providers: r.helpers.Providers, Transports: r.helpers.Transports,
		Credentials: r.helpers.Credentials}
	text, err := client.Complete(ctx, auxiliary.Request{Task: routerTask, Messages: auxiliary.Prompt(policy.RouterSystem,
		policy.RouterPrompt(found, settings, roles, recent, source)), MaxTokens: routerTokens, Temperature: &zero})
	if err != nil {
		if ctx.Err() == nil {
			log.Warn().Str("room", found.ID).Err(err).Msg("A room's router call failed, so every member answers the message")
		}
		return nil, false
	}
	picked, ok := policy.Picked(text, found.Members)
	if !ok {
		// Only the size of the answer is written, as its text may quote the message
		log.Warn().Str("room", found.ID).Int("chars", len(text)).Msg("A room's router call gave no valid pick, so every member answers the " +
			"message")
	}
	return picked, ok
}

// recent returns the messages of the user and the replies of members the router reads before the message at the seq, oldest first: the
// newest routerRecent of those among the routerLookback events before it
func (r *Runtime) recent(ctx context.Context, id string, before int64) ([]room.Event, error) {
	page, err := r.store.Events(ctx, id, max(0, before-routerLookback), routerLookback, false)
	if err != nil {
		return nil, err
	}
	var out []room.Event
	for _, event := range page.Events {
		switch event.Payload.(type) {
		case room.Message, room.Reply:
			if event.Seq < before {
				out = append(out, event)
			}
		}
	}
	return out[max(0, len(out)-routerRecent):], nil
}

// routed writes the router's pick as the room.routed event the decision asked for, only while the room still waits for exactly that
// pick: a stop, a newer message on the thread, or the pick of another icebath written meanwhile leaves this pick unwritten. It writes
// while no preparation of the room runs here, fenced on the log as the plan read it, and plans again when the log moved first, a few
// times at most
func (r *Runtime) routed(ctx context.Context, binding room.Binding, asked room.Draft, picked []string, answered bool) {
	lock := r.gateOf(binding.Room)
	lock.Lock()
	defer lock.Unlock()
	for range appendTries {
		found, err := r.store.Room(ctx, binding.Room, false)
		if err == nil && found.Binding() != binding {
			err = room.ErrAuthority
		}
		if err != nil {
			if !gone(err) {
				r.troubled(ctx, err, "A room could not be read to write its router's pick")
			}
			return
		}
		limits, err := r.limits(ctx)
		if err != nil {
			r.troubled(ctx, err, "The discussion limits could not be read to write a room's router pick")
			return
		}
		shot, err := r.store.Snapshot(ctx, binding.Room)
		if err != nil {
			r.troubled(ctx, err, "A room's index could not be read to write its router's pick")
			return
		}
		decision, _, err := r.planned(ctx, found, shot, limits)
		if err != nil {
			r.troubled(ctx, err, "A room could not be planned to write its router's pick")
			return
		}
		if decision.Kind != policy.Route || decision.Draft.ID != asked.ID {
			return
		}
		_, _, err = r.store.Append(ctx, policy.Routing(found, decision.Draft, picked, answered))
		if clashed(err) {
			continue
		}
		if err != nil {
			r.troubled(ctx, err, "A room's router pick could not be written, so the next look at the room asks again")
		}
		return
	}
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
		log.Warn().Str("profile", profile).Msg("Room member replies did not stop in time when their profile's folder was moved or removed")
		return errors.New("Room member replies were still running when their profile's folder was moved or removed. They are put " +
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

// Waits until nothing more is done for the replies, at most the time given. false when one was still worked on by then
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
// did not end in time has its reply put back and its lease let go here. A lease that could not be let go runs out by itself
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
