package relay

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	botsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Source is the runner source identifier for bot deliveries and Bot Sessions.
const Source = "bots"

// Relay polling, lease renewal, and shutdown timings
const (
	// Fallback interval between queue checks when no wake signal arrives
	idlePoll = 5 * time.Second
	// Lease renewal interval (one-third of the lease duration) and retry delay after a failed renewal
	renewEvery = mail.Lease / 3
	renewRetry = time.Second
	// Interval between checks that Bot Session prompts match current teammate rules
	rulesEvery = 30 * time.Second
	// Interval between pruning expired delivery records
	upkeepEvery = time.Hour
	// Maximum duration a profile is blocked from new claims while its folder moves or is removed
	profileHold = time.Minute
	// Maximum wait time for in-flight followers during profile stop or relay shutdown
	stopWait  = 10 * time.Second
	closeWait = 10 * time.Second
)

// Maximum delivery attempts (initial run plus one retry after a transient provider error)
const mostTries = 2

// Maximum interrupted runs before a delivery is refused as cut off
const mostCuts = 3

// Relay delivers queued bot messages locally via runner.Runner or remotely to peers, tracks runs to completion,
// and dispatches return answers to sending bot sessions.
type Relay struct {
	config *config.Config
	store  *mail.Store
	bots   *roster.Roster
	host   *runner.Runner
	peers  *peers.Peers
	stores *sessions.Registry
	// Prompt registry used to refresh Bot Session prompts when teammate rules change
	prompts *prompt.Registry
	// Process identifier for delivery claims, minted the first time a claim needs it
	process func() string
	// Set once pass asks the store to claim or adopt a delivery for process, the only writes that put process on a delivery, so a relay
	// that never did leaves the database closed when it releases its claims
	claimed atomic.Bool
	mu      sync.Mutex
	// Active delivery followers keyed by delivery ID
	following map[string]*follow
	// Profiles temporarily excluded from new claims while moving, keyed to expiration time
	held map[string]time.Time
	// Reference count of active run-recovery followers per profile, used to watch runs folders
	recovering map[string]int
	// Closed and replaced whenever a bot run finishes in this process
	ranOut chan struct{}
	// Serializes Bot Session creation within this process
	making sync.Mutex
	wake   chan struct{}
	// Signals that the roster changed since the last prompt check
	changed atomic.Bool
	// Human prompts the replies running in each session wait on
	asks asks
	// Last live state each peer reported for the deliveries this process polls, keyed by delivery ID
	remote map[string]string
}

// Service returns the runner service definition for the relay.
func (r *Relay) Service() runner.Service {
	return runner.Service{Name: "bots", Title: "Bots", About: "Delivers messages to local bots and forwards messages to peers",
		Limit: closeWait + time.Second}
}

// Unready returns a diagnostic reason if no session driver is registered on the runner host.
func (r *Relay) Unready() string {
	if _, ok := r.host.Driver(); !ok {
		return "Sessions are unavailable in this icebath, so bot messages are waiting."
	}
	return ""
}

func New(cfg *config.Config, store *mail.Store, bots *roster.Roster, host *runner.Runner, contacts *peers.Peers, stores *sessions.Registry,
	prompts *prompt.Registry) *Relay {
	r := &Relay{config: cfg, store: store, bots: bots, host: host, peers: contacts, stores: stores, prompts: prompts,
		process: sync.OnceValue(func() string { return strs.Random(16) }), following: map[string]*follow{}, held: map[string]time.Time{}, recovering: map[string]int{},
		remote: map[string]string{},
		ranOut: make(chan struct{}), wake: make(chan struct{}, 1)}
	if host != nil {
		// Watch profile live-runs directories so run recovery wakes promptly when a peer process exits
		host.Watch(r.runFolders)
		if store != nil {
			// Watch mail database files so waiters wake on writes from other processes
			host.WatchDatabases(store.Files)
		}
	}
	return r
}

// Returns the live runs directories for profiles currently recovering orphaned deliveries.
func (r *Relay) runFolders() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.recovering))
	for name := range r.recovering {
		out = append(out, filepath.Join(r.config.ProfileDir(name), "runs", "live"))
	}
	return out
}

// Registers a run-recovery watch for the given profile and returns an unregister callback.
func (r *Relay) watchRuns(name string) func() {
	r.mu.Lock()
	r.recovering[name]++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.recovering[name]--; r.recovering[name] <= 0 {
			delete(r.recovering, name)
		}
	}
}

// Returns a channel closed when the next bot run finishes in this process.
func (r *Relay) runEnded() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ranOut
}

// Ended notifies waiting recovery loops when a bot run finishes.
func (r *Relay) Ended(record runner.Record) {
	if record.Source != Source {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	close(r.ranOut)
	r.ranOut = make(chan struct{})
}

// Delivered implements runner.Watcher (bot deliveries are resolved directly by the relay).
func (r *Relay) Delivered(string, runner.Sending) {}

func (r *Relay) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Bots"}}
}

// Start runs the relay loop until ctx is cancelled, then releases all active claims.
func (r *Relay) Start(ctx context.Context, _ *runner.Runner) error {
	r.loop(ctx)
	r.release()
	return nil
}

// Wake triggers an immediate queue pass.
func (r *Relay) Wake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Changed invalidates cached peer bot rosters and schedules an immediate prompt check.
func (r *Relay) Changed() {
	r.changed.Store(true)
	r.bots.Forget()
	r.Wake()
}

// Runs queue passes, relayed and fan-out deadlines, periodic teammate prompt checks, and delivery record pruning until ctx is cancelled.
func (r *Relay) loop(ctx context.Context) {
	var ruled, kept time.Time
	for {
		if ctx.Err() != nil {
			return
		}
		var shifted <-chan struct{}
		if r.host != nil {
			shifted = r.host.Shifted()
		}
		r.pass(ctx)
		// Relayed deliveries and fan-out groups wait on clients and members, not on a session driver.
		r.lapseLinks(ctx, time.Now())
		r.lapseFans(ctx)
		if r.changed.Swap(false) || time.Since(ruled) >= rulesEvery {
			r.rules(ctx)
			ruled = time.Now()
		}
		if time.Since(kept) >= upkeepEvery {
			r.upkeep(ctx)
			kept = time.Now()
		}
		timer := time.NewTimer(idlePoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-r.wake:
		case <-shifted:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// Prunes expired finished deliveries from the store.
func (r *Relay) upkeep(ctx context.Context) {
	removed, err := r.store.Prune(ctx)
	switch {
	case err != nil:
		log.Warn().Err(err).Msg("Could not prune old bot messages")
	case removed > 0:
		log.Info().Int("removed", removed).Msg("Pruned old finished bot messages")
	}
}

// Claims and dispatches due, expired, and orphaned deliveries when a session driver is available.
func (r *Relay) pass(ctx context.Context) {
	if _, ok := r.host.Driver(); !ok {
		return
	}
	due, err := r.store.Due(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("Could not read due bot messages")
		return
	}
	now := time.Now()
	due = append(due, r.overdue(ctx, due, now)...)
	for _, d := range due {
		if ctx.Err() != nil {
			return
		}
		if r.followed(d.ID) || d.Peer == "" && r.paused(d.Target) || d.Peer != "" && r.paused(d.Author.Profile) {
			continue
		}
		id := d.ID
		// Adopt expired, timed-out, or orphaned deliveries regardless of queue position
		expired := d.Status == mail.Queued && d.Run == "" && !d.Until.IsZero() && !now.Before(d.Until) || r.stale(d, now)
		var taken bool
		// Marked before the write, so a claim that commits although the call failed is still released.
		r.claimed.Store(true)
		if d.Process != "" && !d.Held(now) || expired {
			d, taken, err = r.store.Adopt(ctx, id, r.process())
		} else {
			d, taken, err = r.store.Claim(ctx, id, r.process())
		}
		if err != nil {
			log.Warn().Str("delivery", id).Err(err).Msg("Could not claim bot message")
			continue
		}
		if taken {
			r.take(ctx, d)
		}
	}
}

// Returns queued deliveries that have exceeded their lifetime behind other items and were not already returned by Due.
func (r *Relay) overdue(ctx context.Context, due []mail.Delivery, now time.Time) []mail.Delivery {
	waiting, err := r.store.Waiting(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("Could not read waiting bot messages")
		return nil
	}
	given := make(map[string]bool, len(due))
	for _, d := range due {
		given[d.ID] = true
	}
	var out []mail.Delivery
	for _, d := range waiting {
		if !given[d.ID] && r.stale(d, now) {
			out = append(out, d)
		}
	}
	return out
}

// Reports whether a delivery is currently being tracked by this relay.
func (r *Relay) followed(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.following[id]
	return ok
}

// Reports whether new claims for the named profile are temporarily paused during folder relocation.
func (r *Relay) holding(name string, now time.Time) bool {
	if name == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	until, ok := r.held[name]
	if ok && !until.After(now) {
		delete(r.held, name)
		return false
	}
	return ok
}

// Launches a goroutine to track and settle the claimed delivery.
func (r *Relay) take(ctx context.Context, d mail.Delivery) {
	f := newFollow(r, d)
	r.mu.Lock()
	r.following[d.ID] = f
	r.mu.Unlock()
	go func() {
		defer func() {
			r.mu.Lock()
			delete(r.following, d.ID)
			r.mu.Unlock()
			// Wake the relay so the next queued delivery can proceed
			r.Wake()
		}()
		f.work(ctx)
	}()
}

// Holds reports whether active local or peer bot deliveries are currently in flight for name.
func (r *Relay) Holds(name string) string {
	if name == "" {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.following {
		select {
		case <-f.over:
			continue
		default:
		}
		if f.delivery.Target == name || f.delivery.Peer != "" && f.delivery.Author.Profile == name {
			return "Bot messages are still running for profile " + name + ". Stop them, or wait for them to finish."
		}
	}
	return ""
}

// Stop pauses new claims for the profile and waits for its active delivery followers to yield before folder relocation or removal.
func (r *Relay) Stop(name string) error {
	r.mu.Lock()
	r.held[name] = time.Now().Add(profileHold)
	var ours []*follow
	for _, f := range r.following {
		if f.delivery.Target == name || f.delivery.Peer != "" && f.delivery.Author.Profile == name {
			ours = append(ours, f)
		}
	}
	r.mu.Unlock()
	for _, f := range ours {
		f.leave()
	}
	wait := time.NewTimer(stopWait)
	defer wait.Stop()
	if left := outwait(ours, wait.C); left > 0 {
		log.Warn().Str("profile", name).Int("followed", left).Msg("Profile bot messages still active during folder move")
	}
	return nil
}

// Close stops all active followers and releases all claims owned by this process.
func (r *Relay) Close() error {
	r.release()
	return nil
}

// Signals all followers to exit, waits up to closeWait, and releases all claims owned by this process. A relay that never claimed or
// adopted a delivery owns none and follows none, so it leaves the database unopened.
func (r *Relay) release() {
	if !r.claimed.Load() {
		return
	}
	wait := time.NewTimer(closeWait)
	defer wait.Stop()
	for going := r.going(); len(going) > 0; going = r.going() {
		for _, f := range going {
			f.leave()
		}
		if left := outwait(going, wait.C); left > 0 {
			log.Warn().Int("followed", left).Msg("Bot messages still active when relay stopped")
			break
		}
	}
	if err := r.store.Leave(context.Background(), r.process()); err != nil {
		log.Debug().Err(err).Msg("Could not release bot message claims on relay stop")
	}
}

// Returns all active followers with work goroutines that have not yet exited.
func (r *Relay) going() []*follow {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*follow
	for _, f := range r.following {
		select {
		case <-f.over:
		default:
			out = append(out, f)
		}
	}
	return out
}

// Waits until all follows finish or deadline expires, returning the count of unfinished followers.
func outwait(follows []*follow, deadline <-chan time.Time) int {
	for i, f := range follows {
		select {
		case <-f.over:
			continue
		case <-deadline:
		}
		left := 0
		for _, f := range follows[i:] {
			select {
			case <-f.over:
			default:
				left++
			}
		}
		return left
	}
	return 0
}

// Chains returns the bot loop-guard chain store.
func (r *Relay) Chains() mail.Chains {
	return r.store.Chains()
}

// Returns the loop-guard configuration for the named profile.
func (r *Relay) guard(name string) mail.Guard {
	if name == "" {
		return mail.Guard{}
	}
	cfg := r.config.In(name)
	return mail.Guard{On: cfg.GetBool(botsconfig.LoopGuard), Most: cfg.GetInt(botsconfig.LoopMessages),
		Window: cfg.GetDuration(botsconfig.LoopWindow), Pause: cfg.GetDuration(botsconfig.LoopPause)}
}

// Returns the maximum queue wait duration for bot messages targeting the named profile, or 0 when unlimited.
func (r *Relay) queueWait(name string) time.Duration {
	if name == "" {
		return 0
	}
	return max(r.config.In(name).GetDuration(botsconfig.QueueWait), 0)
}

// Returns the maximum lifetime for queued messages, results, and failures for the named profile, or 0 when unlimited.
func (r *Relay) lifetime(name string) time.Duration {
	if name == "" {
		return 0
	}
	return max(r.config.In(name).GetDuration(botsconfig.EnvelopeTTL), 0)
}

// Reports whether a queued message has exceeded its profile's lifetime without starting a run. Answers and notes never expire, and
// neither do the results and failure reports of background runs: they wait in the store until the Bot Session takes them, however long
// it stays busy or icebath stays stopped.
func (r *Relay) stale(d mail.Delivery, now time.Time) bool {
	if d.Status != mail.Queued || d.Run != "" || d.Category != mail.Message {
		return false
	}
	lifetime := r.lifetime(home(d))
	return lifetime > 0 && now.Sub(d.Created) > lifetime
}

// Returns the local profile that governs timeouts for the delivery.
func home(d mail.Delivery) string {
	if d.Peer != "" {
		return d.Author.Profile
	}
	return d.Target
}
