package turns

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// Runtime worker pool, polling, retry, and cleanup constants.
const (
	// Maximum concurrent room workers.
	workers = 4
	// Retry delay for a room with no progress or after a failure, and the pass interval while workers are active.
	idlePoll   = 5 * time.Second
	activePoll = 250 * time.Millisecond
	// Exponential backoff bounds when a room reply fails to start.
	routeBackoff     = time.Second
	routeBackoffMost = 30 * time.Second
	// Retry limits for remote stop requests and stopping-task status races.
	stopTries = 8
	// Retry limit for log appends hitting concurrent updates.
	appendTries = 3
	// Grace period before deferring an indeterminate reply with no run record.
	lostGrace = 60 * time.Second
	// Truncation limits for stored reply errors and deferral reasons. Replicas enforce room.maxReason.
	maxError  = 4096
	maxReason = 1000
	// Maximum process-cutoff restarts before deferring the reply for user review.
	cutTries = 3
	// Interval for pruning expired rooms, files, and old finished tasks.
	upkeepEvery = time.Hour
	// Hold duration blocking new replies for a profile while its directory is moved or removed.
	profileHold = time.Minute
	// Shutdown and profile-stop timeouts.
	stopWait  = 30 * time.Second
	closeWait = 10 * time.Second
)

// Automatic room router model task constants.
const (
	// Auxiliary task name for room routing model configuration.
	routerTask = "room_router"
	// Default router timeout and max output tokens.
	routerTimeout = 20
	routerTokens  = 200
	// Cross-process claim lease duration for a single message routing call.
	routerHold = 2 * time.Minute
	// Maximum recent messages included in router context, scanned from the last routerLookback events.
	routerRecent   = 5
	routerLookback = 64
)

// Helpers supplies registries needed by the automatic room router model task.
type Helpers struct {
	Tasks       *auxiliary.Registry
	Providers   *provider.Registry
	Transports  *transport.Registry
	Credentials *credentials.Registry
}

// Router registers the auxiliary model task used by automatic room routing.
type Router struct{}

func (Router) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: routerTask, Title: "Room routing", About: "The model that picks the members who answer a room message",
		Order: 85, Timeout: routerTimeout, Critical: true}}
}

// Internal stop reasons recorded on interrupted member runs.
const (
	stopWhy  = "The room's work was stopped."
	goneWhy  = "The reply was discarded in its room."
	lostWhy  = "Another icebath is running the room's replies now, so this reply was stopped here."
	movedWhy = "The member's profile folder is being moved or removed, so the reply was stopped and requeued."
	shutWhy  = "icebath stopped, so the reply was stopped and requeued."
	downWhy  = "The rooms service stopped, so the reply was stopped and requeued."
)

// errClosed is returned when starting the runtime after it has been closed.
var errClosed = errors.New("The rooms runtime is closed. Replies cannot run until icebath restarts.")

// Runtime coordinates room preparation, reply execution, lease management, and periodic upkeep for locally hosted rooms.
type Runtime struct {
	config *config.Config
	store  *room.Store
	host   *runner.Runner
	shells *terminal.Terminal
	gate   *approvals.Approvals
	fire   *hooks.Hooks
	// Peer registry used to re-authorize remote members (nil if peer support is disabled).
	peers *peers.Peers
	// Auxiliary task registries used for automatic routing (falls back to all members if nil).
	helpers Helpers
	// Unique ID for this runtime instance used on room leases, runs, and router claims, made the first time one is taken.
	process func() string
	// Startup timestamp used to distinguish prior-process stalls from current-process stalls.
	born time.Time
	// Wake and shutdown signals.
	wake chan struct{}
	quit chan struct{}
	// Tracks active loop and worker goroutines awaited by Close.
	group sync.WaitGroup

	mu sync.Mutex
	// Returns the current process key for host tracking, or "" if unrecorded (nil if unkeyed).
	key func() string
	// Host context active while the service is running.
	ctx context.Context
	// True once Close begins so no new work starts.
	closing bool
	// Rooms currently assigned to a worker goroutine.
	working map[string]bool
	// Active reply attempts keyed by run origin.
	attempts map[string]*attempt
	// Last recovered lease generation per room ID.
	recovered map[string]int64
	// Earliest retry timestamps per room ID (cleared on Wake) and total wake counters.
	later     map[string]time.Time
	wakes     int64
	roomWakes map[string]int64
	// Per-room exponential backoff state after failed starts.
	backoff map[string]delay
	// Rooms waiting on a paused local profile to resume, keyed by room ID.
	paused map[string]string
	// Temporary hold deadlines per profile during directory moves/removals.
	held map[string]time.Time
	// Per-room mutexes serializing Prepare and Edit calls.
	gates map[string]*sync.Mutex
	// Active local router calls and rooms awaiting retry after remote/deferred routing claims.
	routing  map[string]room.Room
	unrouted map[string]room.Binding
	// moved closes when a running reply enters or leaves a tool, for room watchers.
	moved chan struct{}
	// drained closes when the last worker leaves, for shutdown waiting on workers.
	drained chan struct{}
	// Highest snapshot index capacity requested so far.
	widened int64
	// Last upkeep run timestamp and round-robin room cursor.
	tidied time.Time
	cursor int
	// Configurable durations overriding idlePoll, lostGrace, and profileHold in tests.
	idle, grace, holdFor time.Duration
	// faulted is set when a failure was logged since the loop's last pass, so the loop retries after idle instead of waiting for the
	// next change.
	faulted atomic.Bool
}

func New(cfg *config.Config, store *room.Store, host *runner.Runner, shells *terminal.Terminal, gate *approvals.Approvals,
	fire *hooks.Hooks, pe *peers.Peers, helpers Helpers) *Runtime {
	return &Runtime{config: cfg, store: store, host: host, shells: shells, gate: gate, fire: fire, peers: pe, helpers: helpers,
		process: sync.OnceValue(room.NewProcess), born: time.Now(), wake: make(chan struct{}, 1), quit: make(chan struct{}), working: map[string]bool{},
		attempts: map[string]*attempt{}, recovered: map[string]int64{}, later: map[string]time.Time{}, roomWakes: map[string]int64{},
		backoff: map[string]delay{}, paused: map[string]string{}, held: map[string]time.Time{}, gates: map[string]*sync.Mutex{},
		routing: map[string]room.Room{}, unrouted: map[string]room.Binding{}, idle: idlePoll, grace: lostGrace, holdFor: profileHold}
}

// Keyed configures the process key lookup function used to track which instance admitted an attempt.
func (r *Runtime) Keyed(key func() string) {
	r.mu.Lock()
	r.key = key
	r.mu.Unlock()
}

// Sources returns the runner source descriptor for rooms.
func (r *Runtime) Sources() []runner.Source {
	return []runner.Source{{Name: room.Source, Title: "Rooms"}}
}

// Service returns the background service descriptor for the rooms runtime.
func (r *Runtime) Service() runner.Service {
	return runner.Service{Name: "rooms", Title: "Rooms", About: "Runs member replies for the rooms hosted by this icebath",
		Limit: closeWait + time.Second}
}

// Start runs the room polling loop until ctx is canceled, then stops active runs and releases leases.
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
		// Runtime was closed externally while loop exited before ctx was canceled.
		return runner.Down(errClosed)
	}
	why := downWhy
	if errors.Is(context.Cause(ctx), runner.ErrShutdown) {
		why = shutWhy
	}
	return r.wind(why, r.unworked())
}

// Wake clears per-room backoff delays and triggers an immediate poll.
func (r *Runtime) Wake() {
	r.mu.Lock()
	r.wakes++
	clear(r.later)
	r.mu.Unlock()
	r.signal()
}

// signal sends a non-blocking wake notification to the polling loop.
func (r *Runtime) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// stopping reports whether the runtime is closing or its host context has been canceled.
func (r *Runtime) stopping() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closing || r.ctx != nil && r.ctx.Err() != nil
}

// Looking reports whether the room runtime loop is actively running.
func (r *Runtime) Looking() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ctx != nil && r.ctx.Err() == nil && !r.closing
}

// loop runs periodic upkeep, room dispatch passes, and owed grant revocations until shutdown. It wakes on Wake, on every change to
// the rooms database (including writes by other icebath processes and lapsing leases, router claims, and owed revokes), at room retry
// deadlines, and at the next upkeep.
func (r *Runtime) loop(ctx context.Context) {
	defer r.group.Done()
	if _, err := r.limits(ctx); err != nil {
		r.troubled(ctx, err, "Failed to apply configured discussion limits, retrying during room preparation")
	}
	r.sweep(ctx)
	for {
		// Take the change signal before the pass so a change that lands during it wakes the next one.
		changes := r.store.Changes()
		r.faulted.Store(false)
		r.upkeep(ctx)
		r.pass(ctx)
		r.revokeOwed(ctx)
		timer := time.NewTimer(r.period())
	wait:
		for {
			shifted := r.host.Shifted()
			if r.unpaused() {
				timer.Stop()
				break
			}
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-r.quit:
				timer.Stop()
				return
			case <-r.wake:
				timer.Stop()
				break wait
			case <-shifted:
				if r.unpaused() {
					timer.Stop()
					break wait
				}
			case <-changes:
				timer.Stop()
				break wait
			case <-timer.C:
				break wait
			}
		}
	}
}

// holdPaused records that room id is waiting for paused profile to resume.
func (r *Runtime) holdPaused(id, profile string) {
	r.mu.Lock()
	r.paused[id] = profile
	r.mu.Unlock()
}

// unpaused clears retry delays only for rooms waiting on a paused profile that has resumed.
func (r *Runtime) unpaused() bool {
	r.mu.Lock()
	if len(r.paused) == 0 {
		r.mu.Unlock()
		return false
	}
	waiting := maps.Clone(r.paused)
	r.mu.Unlock()
	var ready []string
	for id, profile := range waiting {
		if r.host.Held(profile) == "" {
			ready = append(ready, id)
		}
	}
	if len(ready) == 0 {
		return false
	}
	r.mu.Lock()
	woke := false
	for _, id := range ready {
		if r.paused[id] == waiting[id] {
			delete(r.paused, id)
			delete(r.later, id)
			delete(r.backoff, id)
			r.roomWakes[id]++
			woke = true
		}
	}
	r.mu.Unlock()
	return woke
}

// sweep queues every room this icebath hosts for one preparation at startup. Due lists only rooms with unindexed events or tasks,
// so a message that an earlier process left waiting for its router answer would otherwise wait for the room's next change.
func (r *Runtime) sweep(ctx context.Context) {
	hosted, err := r.store.Hosted(ctx)
	if err != nil {
		r.troubled(ctx, err, "Failed to list hosted rooms for their first preparation")
		return
	}
	r.mu.Lock()
	for _, binding := range hosted {
		r.unrouted[binding.Room] = binding
	}
	r.mu.Unlock()
}

// period returns the wait until the next pass when no change arrives: the next upkeep, the idle retry after a failure, the active
// pass interval while workers run, or the earliest room retry deadline.
func (r *Runtime) period() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	period := max(time.Until(r.tidied.Add(upkeepEvery)), activePoll)
	if r.faulted.Load() {
		period = min(period, r.idle)
	}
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

// pass dispatches workers in round-robin order for owned rooms with due work or pending unrouted messages.
func (r *Runtime) pass(ctx context.Context) {
	if r.stopping() {
		return
	}
	due, err := r.store.Due(ctx)
	if err != nil {
		r.troubled(ctx, err, "Failed to list rooms with pending work")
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
		r.troubled(ctx, err, "Failed to list owned rooms")
		return
	}
	if len(owned) == 0 {
		return
	}
	// Owned returns room IDs sorted for binary search. A room no longer owned here leaves the routing retries too.
	r.mu.Lock()
	due = slices.DeleteFunc(due, func(binding room.Binding) bool {
		_, kept := slices.BinarySearch(owned, binding.Room)
		if !kept {
			delete(r.unrouted, binding.Room)
			delete(r.paused, binding.Room)
		}
		return !kept
	})
	r.mu.Unlock()
	if len(due) == 0 {
		return
	}
	standings, err := r.store.Standings(ctx)
	if err != nil {
		r.troubled(ctx, err, "Failed to read room work standings")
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
		// Worker preparation will re-trigger routing if the message is still waiting.
		r.mu.Lock()
		delete(r.unrouted, binding.Room)
		r.mu.Unlock()
		go r.work(binding)
	}
}

// revive clears stalls recorded before this process started so they are retried once on startup.
func (r *Runtime) revive(ctx context.Context, id string) bool {
	stall, err := r.store.Stalled(ctx, id)
	if err != nil || !stall.Stalled || !stall.At.Before(r.born) {
		return false
	}
	if err := r.store.Unstall(ctx, id); err != nil {
		r.troubled(ctx, err, "Failed to clear prior-process room stall")
		return false
	}
	log.Info().Str("room", id).Str("error", stall.Error).Msg("Retrying room stalled before startup")
	return true
}

// claim reserves a room for a worker if capacity allows and it is not already active or backed off.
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

// woken returns the current wake counter for room id used by workers to detect concurrent wakes.
func (r *Runtime) woken(id string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.wakes + r.roomWakes[id]
}

// leave releases a room from active worker tracking, scheduling a retry delay unless woken concurrently. It wakes the loop when the
// pool was full, a wake arrived meanwhile, or a retry deadline was set, so the loop's next wait covers it.
func (r *Runtime) leave(id string, until time.Time, seen int64) {
	r.mu.Lock()
	woke := r.wakes+r.roomWakes[id] != seen
	again := len(r.working) >= workers || woke || !until.IsZero()
	delete(r.working, id)
	if len(r.working) == 0 && r.drained != nil {
		close(r.drained)
		r.drained = nil
	}
	if !until.IsZero() && !woke {
		r.later[id] = until
	}
	r.mu.Unlock()
	if again {
		r.signal()
	}
	r.group.Done()
}

// upkeep periodically prunes expired rooms, orphaned files, expired replicas, and old finished tasks.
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
		r.troubled(ctx, err, "Failed to prune expired disbanded rooms")
	} else if gone > 0 {
		log.Info().Int("rooms", gone).Msg("Pruned expired disbanded rooms")
	}
	if changed, err := r.store.Reconcile(ctx); err != nil {
		r.troubled(ctx, err, "Failed to reconcile room files")
	} else if changed > 0 {
		log.Debug().Int("files", changed).Msg("Reconciled room files")
	}
	if gone, err := r.store.Sweep(ctx); err != nil {
		r.troubled(ctx, err, "Failed to sweep expired room files")
	} else if gone > 0 {
		log.Debug().Int("files", gone).Msg("Swept expired room files")
	}
	if gone, err := r.store.PruneGuests(ctx); err != nil {
		r.troubled(ctx, err, "Failed to prune expired guest replies")
	} else if gone > 0 {
		log.Debug().Int("replies", gone).Msg("Pruned expired guest replies")
	}
	if gone, err := r.store.SweepGuests(ctx); err != nil {
		r.troubled(ctx, err, "Failed to sweep expired guest files")
	} else if gone > 0 {
		log.Debug().Int("files", gone).Msg("Swept expired guest files")
	}
	if gone, err := r.store.PruneReplicas(ctx); err != nil {
		r.troubled(ctx, err, "Failed to prune disbanded room replicas")
	} else if gone > 0 {
		log.Info().Int("rooms", gone).Msg("Pruned disbanded room replicas")
	}
	hosted, err := r.store.Hosted(ctx)
	if err != nil {
		r.troubled(ctx, err, "Failed to list hosted rooms for task pruning")
		return
	}
	for _, binding := range hosted {
		if gone, err := r.store.PruneTasks(ctx, binding.Room); err != nil {
			r.troubled(ctx, err, "Failed to prune old finished tasks for room")
		} else if gone > 0 {
			log.Debug().Str("room", binding.Room).Int("replies", gone).Msg("Pruned old finished tasks for room")
		}
	}
}

// troubled logs a warning unless the error is due to shutdown or a closed store, and has the loop retry after idle.
func (r *Runtime) troubled(ctx context.Context, err error, what string) {
	if ctx.Err() != nil || errors.Is(err, room.ErrClosed) || errors.Is(err, context.Canceled) {
		return
	}
	r.faulted.Store(true)
	log.Warn().Err(err).Msg(what)
}

// gateOf returns the per-room preparation/edit mutex.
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

// Edit runs change under the room's preparation lock so roster edits cannot race with planning.
func (r *Runtime) Edit(id string, change func() error) error {
	lock := r.gateOf(id)
	lock.Lock()
	defer lock.Unlock()
	return change()
}

// planned computes the policy decision using historical event rosters and settings active when the discussion started.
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

// settingsAt returns the room settings active prior to the newest user message in shot, or default settings if none were saved.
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
		return settings, errors.New("Failed to read room settings. Save the room settings again.")
	}
	return saved, nil
}

// route asynchronously runs automatic routing for a message after claiming a cross-process router lock.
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
	_, activeRoute := r.routing[key]
	switch {
	case r.closing || activeRoute:
		// An active local call will write its selection and wake rooms when finished.
		r.mu.Unlock()
		return
	case base == nil || base.Err() != nil:
		r.unrouted[found.ID] = found.Binding()
		r.mu.Unlock()
		return
	}
	delete(r.unrouted, found.ID)
	r.routing[key] = found
	r.group.Add(1)
	r.mu.Unlock()
	done := func() {
		r.mu.Lock()
		delete(r.routing, key)
		r.mu.Unlock()
		r.group.Done()
	}
	claimed, err := r.store.ClaimRouter(ctx, found.ID, asked.Discussion, r.process(), time.Now().Add(routerHold))
	if err != nil || !claimed {
		if err != nil {
			r.troubled(ctx, err, "Failed to claim room router call, retrying on next poll")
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
		// Cancel the router call if the runtime closes or the host context exits.
		go func() {
			select {
			case <-r.quit:
				cancel()
			case <-call.Done():
			}
		}()
		picked, answered := r.pick(call, found, settings, source)
		written := call.Err() != nil || r.routed(call, found.Binding(), decision.Draft, picked, answered)
		if err := r.store.ReleaseRouter(context.WithoutCancel(call), found.ID, asked.Discussion, r.process()); err != nil {
			r.troubled(base, err, "Failed to release room router claim. It will expire automatically")
		}
		if !written {
			r.unrouteLater(found.Binding())
			return
		}
		r.Wake()
	}()
}

// pick invokes the auxiliary router model to select which members should respond, falling back to all members on failure.
func (r *Runtime) pick(ctx context.Context, found room.Room, settings room.Settings, source room.Event) ([]string, bool) {
	if r.helpers.Tasks == nil {
		return nil, false
	}
	recent, err := r.recent(ctx, found.ID, source.Seq)
	if err != nil {
		r.troubled(ctx, err, "Failed to read recent messages for router, proceeding without context")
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
			log.Warn().Str("room", found.ID).Err(err).Msg("Room router call failed, defaulting to all members")
		}
		return nil, false
	}
	picked, ok := policy.Picked(text, found.Members)
	if !ok {
		// Log only response length to avoid leaking message content.
		log.Warn().Str("room", found.ID).Int("chars", len(text)).Msg("Room router returned an invalid selection, defaulting to all members")
	}
	return picked, ok
}

// recent returns up to routerRecent user messages or member replies preceding seq before, in chronological order.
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

// routed appends the router's member selection under the room lock if the room is still awaiting that routing decision. It reports
// false when the selection could not be written and the message still waits for its route.
func (r *Runtime) routed(ctx context.Context, binding room.Binding, asked room.Draft, picked []string, answered bool) (written bool) {
	lock := r.gateOf(binding.Room)
	lock.Lock()
	defer lock.Unlock()
	for range appendTries {
		found, err := r.store.Room(ctx, binding.Room, false)
		if err == nil && found.Binding() != binding {
			err = room.ErrAuthority
		}
		if err != nil {
			if written = gone(err); !written {
				r.troubled(ctx, err, "Failed to read room before writing router selection")
			}
			return
		}
		limits, err := r.limits(ctx)
		if err != nil {
			r.troubled(ctx, err, "Failed to read discussion limits before writing router selection")
			return
		}
		shot, err := r.store.Snapshot(ctx, binding.Room)
		if err != nil {
			r.troubled(ctx, err, "Failed to read room snapshot before writing router selection")
			return
		}
		decision, _, err := r.planned(ctx, found, shot, limits)
		if err != nil {
			r.troubled(ctx, err, "Failed to re-plan room before writing router selection")
			return
		}
		// A Stop, a newer message on the thread, or another process's answer made this answer moot.
		if decision.Kind != policy.Route || decision.Draft.ID != asked.ID {
			written = true
			return
		}
		_, _, err = r.store.Append(ctx, policy.Routing(found, decision.Draft, picked, answered))
		if clashed(err) {
			continue
		}
		if err != nil {
			r.troubled(ctx, err, "Failed to append router selection, retrying after a short wait")
			return
		}
		written = true
		return
	}
	return false
}

// unrouteLater queues binding for another routing attempt after idle. Its message is not due work on its own once indexed, so
// without the queue it would wait for the room's next change, and the delay keeps a failing store from asking the router in a loop.
func (r *Runtime) unrouteLater(binding room.Binding) {
	r.mu.Lock()
	r.unrouted[binding.Room] = binding
	r.later[binding.Room] = time.Now().Add(r.idle)
	r.mu.Unlock()
	r.signal()
}

// Holds reports whether active room member attempts (local or remote) or auxiliary router calls are currently running for name.
func (r *Runtime) Holds(name string) string {
	if name == "" {
		return ""
	}
	fallback := profile.Default
	if r.config != nil && r.config.Profile() != "" {
		fallback = r.config.Profile()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.attempts {
		select {
		case <-a.over:
			continue
		default:
		}
		if (!a.remote && a.member.Profile == name) || (a.remote && roomUsesProfile(a.found, fallback, name)) {
			return "Room replies are still running for profile " + name + ". Stop the room's work, or wait for it to finish."
		}
	}
	for _, found := range r.routing {
		if roomUsesProfile(found, fallback, name) {
			return "A room message is still being routed for profile " + name + ". Wait a moment for routing to finish."
		}
	}
	return ""
}

// roomUsesProfile reports whether found has a local member or invited remote peer backed by name (or falls back to fallback when none exist).
func roomUsesProfile(found room.Room, fallback, name string) bool {
	hasLocal := false
	for _, m := range found.Members {
		if !m.Remote() && m.Profile != "" {
			hasLocal = true
			if m.Profile == name {
				return true
			}
		}
		if m.Peer != nil && m.Peer.Via != "" {
			hasLocal = true
			if m.Peer.Via == name {
				return true
			}
		}
	}
	return !hasLocal && name == fallback
}

// Stop holds new replies for profile and cancels its locally running attempts before a profile directory move or removal.
func (r *Runtime) Stop(profile string) error {
	r.hold(profile)
	held := r.running(func(a *attempt) bool { return !a.remote && a.member.Profile == profile })
	for _, a := range held {
		a.halt(movedWhy)
	}
	if !settled(held, stopWait) {
		log.Warn().Str("profile", profile).Msg("Room member replies did not stop in time for profile directory change")
		return errors.New("Room member replies were still running when the profile directory was moved or removed. They will be requeued once stopped.")
	}
	return nil
}

// hold blocks new reply starts for profile until holdFor elapses.
func (r *Runtime) hold(profile string) {
	r.mu.Lock()
	r.held[profile] = time.Now().Add(r.holdFor)
	r.mu.Unlock()
}

// running returns active attempts matching pick (or all active attempts if pick is nil).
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

// settled waits up to wait for every attempt in held to finish teardown.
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

// Close shuts down the runtime, waits for active loops and workers, and releases remaining rooms on timeout.
func (r *Runtime) Close() error {
	r.mu.Lock()
	first := !r.closing
	r.closing = true
	r.mu.Unlock()
	if first {
		close(r.quit)
	}
	// No new goroutines can join the WaitGroup once closing is set.
	ended := make(chan struct{})
	go func() {
		r.group.Wait()
		close(ended)
	}()
	return r.wind(shutWhy, ended)
}

// unworked returns a channel that closes when all workers finish or after closeWait.
func (r *Runtime) unworked() <-chan struct{} {
	ended := make(chan struct{})
	r.mu.Lock()
	if len(r.working) == 0 {
		r.mu.Unlock()
		close(ended)
		return ended
	}
	if r.drained == nil {
		r.drained = make(chan struct{})
	}
	drained := r.drained
	r.mu.Unlock()
	go func() {
		defer close(ended)
		timer := time.NewTimer(closeWait)
		defer timer.Stop()
		select {
		case <-drained:
		case <-timer.C:
		}
	}()
	return ended
}

// wind halts active local runs and requeues any attempts with workers that do not exit within closeWait.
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
		// Remote member replies continue running on the peer host for the next lease holder to recover via receipt.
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
