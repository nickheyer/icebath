package relay

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	botsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Source of the runs that answer the deliveries into Bot Sessions, and of the Bot Sessions themselves
const Source = "bots"

// Timings of the relay
const (
	// Between two looks at the deliveries that are due, while nothing wakes the relay sooner
	idlePoll = 5 * time.Second
	// Between two renewals of the claim on a delivery followed here, a third of the time a claim holds, and between two tries of a renewal
	// that failed
	renewEvery = mail.Lease / 3
	renewRetry = time.Second
	// Between two looks at whether the prompt of every Bot Session holds the teammate rules of its bot as they stand
	rulesEvery = 30 * time.Second
	// Between two prunes of what is kept of the deliveries that ended
	upkeepEvery = time.Hour
	// Longest no delivery of a profile is claimed after its folder was asked to move or go, while the runner host waives it
	profileHold = time.Minute
	// Longest a stop of a profile waits for the deliveries of it followed here, and icebath stopping for every one
	stopWait  = 10 * time.Second
	closeWait = 10 * time.Second
)

// Runs a delivery gets: the first, and one more after a failure that a try again may mend
const mostTries = 2

// Times the icebath that answered a delivery may go away under it before its reply began, after which it is given up as not delivered
const mostCuts = 3

// Relay answers deliveries into Bot Sessions. One icebath claims each delivery when it is first in line, and either runs it on the
// runner host in its Bot Session or forwards it to a peer's icebath. It follows the delivery to its end, settles it, and sends the answer
// back to the sender bot as a new delivery. When the icebath following a delivery stops, the next icebath to check takes it over
type Relay struct {
	config *config.Config
	store  *mail.Store
	bots   *roster.Roster
	host   *runner.Runner
	peers  *peers.Peers
	stores *sessions.Registry
	// What builds the prompts of sessions, asked to build that of a Bot Session again once its teammate rules changed
	prompts *prompt.Registry
	// Id of this run of icebath among the claims on deliveries
	process string
	mu      sync.Mutex
	// Deliveries followed here, by id
	following map[string]*follow
	// Profiles whose folder moves, held from new claims until the time
	held map[string]time.Time
	// Profiles with a delivery settled from the record of a run an icebath that went away left, by how many, whose runs folder is watched
	recovering map[string]int
	// Closed and made anew once a run of the bots ends in this icebath
	ranOut chan struct{}
	// One Bot Session is made at a time in this icebath
	making sync.Mutex
	wake   chan struct{}
	// The roster changed since the prompts of the Bot Sessions were last looked at
	changed atomic.Bool
}

// The relay as a service of this icebath
func (r *Relay) Service() runner.Service {
	return runner.Service{Name: "bots", Title: "Bots", About: "Delivers messages to this computer's bots and forwards messages to peers",
		Limit: closeWait + time.Second}
}

// Why the relay is not ready: nothing runs sessions in this icebath, so no message is taken up. Empty once something does
func (r *Relay) Unready() string {
	if _, ok := r.host.Driver(); !ok {
		return "Sessions are unavailable in this icebath, so bot messages are waiting."
	}
	return ""
}

func New(cfg *config.Config, store *mail.Store, bots *roster.Roster, host *runner.Runner, contacts *peers.Peers, stores *sessions.Registry,
	prompts *prompt.Registry) *Relay {
	r := &Relay{config: cfg, store: store, bots: bots, host: host, peers: contacts, stores: stores, prompts: prompts,
		process: strs.Random(16), following: map[string]*follow{}, held: map[string]time.Time{}, recovering: map[string]int{},
		ranOut: make(chan struct{}), wake: make(chan struct{}, 1)}
	if host != nil {
		// A run of another icebath that ends changes the runs folder of its profile, which closes Shifted for a delivery settled from it
		host.Watch(r.runFolders)
		if store != nil {
			// Another icebath's write changes the file of the bots, which closes Shifted for a wait on a delivery
			host.WatchDatabases(store.Files)
		}
	}
	return r
}

// The live runs folders of the profiles with a delivery settled from the record of its run
func (r *Relay) runFolders() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.recovering))
	for name := range r.recovering {
		out = append(out, filepath.Join(r.config.ProfileDir(name), "runs", "live"))
	}
	return out
}

// Watches the runs folder of the profile while a delivery is settled from the record of its run there, until the returned func is called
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

// A channel that closes once a run of the bots ends in this icebath
func (r *Relay) runEnded() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ranOut
}

// Told by the runner host that a run ended here, such as one an icebath that went away left and this one ended as cut off
func (r *Relay) Ended(record runner.Record) {
	if record.Source != Source {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	close(r.ranOut)
	r.ranOut = make(chan struct{})
}

// Told by the runner host that a result of a run was delivered. The relay delivers its own
func (r *Relay) Delivered(string, runner.Sending) {}

func (r *Relay) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Bots"}}
}

// Runs the loop of the relay while the service runs. As it stops what is followed here is let go, so what still waits is taken up by
// the next icebath that looks, or by this one once the service is up again
func (r *Relay) Start(ctx context.Context, _ *runner.Runner) error {
	r.loop(ctx)
	r.release()
	return nil
}

// Looks at the deliveries now rather than at the next poll
func (r *Relay) Wake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Says the roster changed, such as a profile made a bot: the prompts of the Bot Sessions are looked at now rather than within half a minute,
// and what the peers told of their bots is asked of them again
func (r *Relay) Changed() {
	r.changed.Store(true)
	r.bots.Forget()
	r.Wake()
}

// The loop: what is due taken up every few seconds and at once when woken, the prompts of the Bot Sessions kept in step with their teammate
// rules every half a minute, what ended pruned every hour
func (r *Relay) loop(ctx context.Context) {
	var ruled, kept time.Time
	for {
		if ctx.Err() != nil {
			return
		}
		r.pass(ctx)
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
		case <-timer.C:
		}
		timer.Stop()
	}
}

// Removes what is kept of the deliveries that ended long ago, saying how many went
func (r *Relay) upkeep(ctx context.Context) {
	removed, err := r.store.Prune(ctx)
	switch {
	case err != nil:
		log.Warn().Err(err).Msg("Old bot messages could not be pruned")
	case removed > 0:
		log.Info().Int("removed", removed).Msg("Pruned old finished bot messages")
	}
}

// One look at what is due: deliveries whose icebath went away are settled from the record of their run or put back to wait, those that
// waited past their queue wait or their lifetime are refused, and each first in its line is claimed and answered here. Nothing is claimed by
// an icebath in which nothing drives sessions, nor of a profile whose folder moves
func (r *Relay) pass(ctx context.Context) {
	if _, ok := r.host.Driver(); !ok {
		return
	}
	due, err := r.store.Due(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("The due bot messages could not be read")
		return
	}
	now := time.Now()
	due = append(due, r.overdue(ctx, due, now)...)
	for _, d := range due {
		if ctx.Err() != nil {
			return
		}
		if r.followed(d.ID) || r.holding(d.Target, now) || d.Peer != "" && r.holding(d.Author.Profile, now) {
			continue
		}
		id := d.ID
		// One whose icebath went away, or that waited past its queue wait or its lifetime never given to its bot, is taken whatever its place
		// in line
		expired := d.Status == mail.Queued && d.Run == "" && !d.Until.IsZero() && !now.Before(d.Until) || r.stale(d, now)
		var taken bool
		if d.Process != "" && !d.Held(now) || expired {
			d, taken, err = r.store.Adopt(ctx, id, r.process)
		} else {
			d, taken, err = r.store.Claim(ctx, id, r.process)
		}
		if err != nil {
			log.Warn().Str("delivery", id).Err(err).Msg("A bot message could not be claimed")
			continue
		}
		if taken {
			r.take(ctx, d)
		}
	}
}

// Deliveries that waited past their lifetime behind others of their line, never given to their bot and held by no claim, which Due gives
// only once they come first in their line or their queue wait passed. None of those it gave already
func (r *Relay) overdue(ctx context.Context, due []mail.Delivery, now time.Time) []mail.Delivery {
	waiting, err := r.store.Waiting(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("The waiting bot messages could not be read")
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

// Whether a delivery is followed here now
func (r *Relay) followed(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.following[id]
	return ok
}

// Whether the profile is held from new claims as its folder moves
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

// Follows the delivery claimed here to its end on a goroutine of its own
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
			// The next delivery of its line may go now
			r.Wake()
		}()
		f.work(ctx)
	}()
}

// Stops what is followed here of the profile before its folder moves or goes, and holds it from new claims for a while: its runs the
// runner host stopped already, so their deliveries go back to wait, and those to the bots of its peers are let go for the next look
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
		log.Warn().Str("profile", name).Int("followed", left).Msg("A profile's bot messages were still being followed when its folder moved")
	}
	return nil
}

// Lets go of what is followed here once the loop stopped, as icebath stops or as the service goes down: each follow left, a while waited
// for them to end, and every claim of this icebath let go, so what still waits is taken up by the next icebath that looks
func (r *Relay) Close() error {
	r.release()
	return nil
}

// Leaves every follow, waits a while for them to end, and lets go of every claim of this icebath. A follow taken while the others ended is
// left and waited for too, within the same while
func (r *Relay) release() {
	wait := time.NewTimer(closeWait)
	defer wait.Stop()
	for going := r.going(); len(going) > 0; going = r.going() {
		for _, f := range going {
			f.leave()
		}
		if left := outwait(going, wait.C); left > 0 {
			log.Warn().Int("followed", left).Msg("Bot messages were still being followed when the relay stopped")
			break
		}
	}
	if err := r.store.Leave(context.Background(), r.process); err != nil {
		log.Debug().Err(err).Msg("This icebath's bot message claims were not released when the relay stopped")
	}
}

// The follows of the relay whose work goes on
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

// Waits for each of the follows to end until the deadline: how many had not ended by then, 0 once all did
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

// The chains of the bots, which the message tool asks before a bot's message goes and the relay tells of each turn it hands a bot
func (r *Relay) Chains() mail.Chains {
	return r.store.Chains()
}

// How the loop guard of the Bot Session of the profile is set
func (r *Relay) guard(name string) mail.Guard {
	if name == "" {
		return mail.Guard{}
	}
	cfg := r.config.In(name)
	return mail.Guard{On: cfg.GetBool(botsconfig.LoopGuard), Most: cfg.GetInt(botsconfig.LoopMessages),
		Window: cfg.GetDuration(botsconfig.LoopWindow), Pause: cfg.GetDuration(botsconfig.LoopPause)}
}

// Longest a message of a bot into the Bot Session of the profile waits behind what goes on there, zero for no limit
func (r *Relay) queueWait(name string) time.Duration {
	if name == "" {
		return 0
	}
	return max(r.config.In(name).GetDuration(botsconfig.QueueWait), 0)
}

// Longest a message, a result or a failure into the Bot Session of the profile, or from the profile to a bot of a peer, waits to be taken
// up before it is refused as not delivered, whatever is ahead of it. Zero for no limit
func (r *Relay) lifetime(name string) time.Duration {
	if name == "" {
		return 0
	}
	return max(r.config.In(name).GetDuration(botsconfig.EnvelopeTTL), 0)
}

// Whether the delivery waited past its lifetime never given to its bot: one that waits with no run, a message, a result or a failure,
// never an answer or a note, which bring back what came of an earlier message, older than the lifetime of the profile it waits under while
// that profile sets one
func (r *Relay) stale(d mail.Delivery, now time.Time) bool {
	if d.Status != mail.Queued || d.Run != "" {
		return false
	}
	switch d.Category {
	case mail.Message, mail.Result, mail.Failure:
	default:
		return false
	}
	lifetime := r.lifetime(home(d))
	return lifetime > 0 && now.Sub(d.Created) > lifetime
}

// Profile of this icebath whose settings bound how long the delivery waits: the one it goes to, or the one that sent it for one carried to
// a peer
func home(d mail.Delivery) string {
	if d.Peer != "" {
		return d.Author.Profile
	}
	return d.Target
}
