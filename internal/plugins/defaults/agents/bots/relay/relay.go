package relay

import (
	"context"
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
	// Between two looks at a delivery followed here: whether a stop was asked, whether its queue wait passed
	followPoll = time.Second
	// Between two renewals of the claim on a delivery followed here, a third of the time a claim holds
	renewEvery = mail.Lease / 3
	// Between two looks at whether the prompt of every Bot Session holds the teammate rules of its bot as they stand
	rulesEvery = 30 * time.Second
	// Between two prunes of what is kept of the deliveries that ended
	upkeepEvery = time.Hour
	// Longest no delivery of a profile is claimed after its folder was asked to move or go, while the runner host waives it
	profileHold = time.Minute
	// Longest a stop of a profile waits for the deliveries of it followed here, and icebath stopping for every one
	stopWait  = 10 * time.Second
	closeWait = 10 * time.Second
	// Between two looks at whether a delivery a caller waits for ended
	waitPoll = 500 * time.Millisecond
)

// Runs a delivery gets: the first, and one more after a failure that a try again may mend
const mostTries = 2

// Times the icebath that answered a delivery may go away under it before its reply began, after which it is given up as not delivered
const mostCuts = 3

// What has the deliveries into Bot Sessions answered: each one, once it is first in its line, is claimed by one icebath, answered as a run of
// the runner host in the Bot Session it goes into, or carried to the icebath of a peer, followed to its end and settled, its answer going back
// to the bot that sent it as a delivery of its own. Deliveries no icebath follows any more, as theirs went away, are taken up by the next
// that looks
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
	// One Bot Session is made at a time in this icebath
	making sync.Mutex
	wake   chan struct{}
	// The roster changed since the prompts of the Bot Sessions were last looked at
	stale atomic.Bool
}

// The relay as a service of this icebath
func (r *Relay) Service() runner.Service {
	return runner.Service{Name: "bots", Title: "Bots", About: "Has the messages to the bots of this computer answered and carried to peers",
		Limit: closeWait + time.Second}
}

// Why the relay is not ready: nothing runs sessions in this icebath, so no message is taken up; empty once something does
func (r *Relay) Unready() string {
	if _, ok := r.host.Driver(); !ok {
		return "Nothing runs sessions in this icebath, so the messages of the bots wait."
	}
	return ""
}

func New(cfg *config.Config, store *mail.Store, bots *roster.Roster, host *runner.Runner, contacts *peers.Peers, stores *sessions.Registry,
	prompts *prompt.Registry) *Relay {
	return &Relay{config: cfg, store: store, bots: bots, host: host, peers: contacts, stores: stores, prompts: prompts,
		process: strs.Random(16), following: map[string]*follow{}, held: map[string]time.Time{}, wake: make(chan struct{}, 1)}
}

func (r *Relay) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Bots"}}
}

// Runs the loop of the relay while the service runs; as it stops what is followed here is let go, so what still waits is taken up by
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
	r.stale.Store(true)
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
		if r.stale.Swap(false) || time.Since(ruled) >= rulesEvery {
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
		log.Warn().Err(err).Msg("What is kept of the messages of the bots could not be pruned")
	case removed > 0:
		log.Info().Int("removed", removed).Msg("Pruned the messages of the bots that ended long ago")
	}
}

// One look at what is due: deliveries whose icebath went away are settled from the record of their run or put back to wait, those that
// waited past their queue wait are refused, and each first in its line is claimed and answered here. Nothing is claimed by an icebath in
// which nothing drives sessions, nor of a profile whose folder moves
func (r *Relay) pass(ctx context.Context) {
	if _, ok := r.host.Driver(); !ok {
		return
	}
	due, err := r.store.Due(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("The messages of the bots that are due could not be read")
		return
	}
	now := time.Now()
	for _, d := range due {
		if ctx.Err() != nil {
			return
		}
		if r.followed(d.ID) || r.holding(d.Target, now) || d.Peer != "" && r.holding(d.Author.Profile, now) {
			continue
		}
		id := d.ID
		// One whose icebath went away, or that waited past its queue wait never given to its bot, is taken whatever its place in line
		expired := d.Status == mail.Queued && d.Run == "" && !d.Until.IsZero() && !now.Before(d.Until)
		var taken bool
		if d.Process != "" && !d.Held(now) || expired {
			d, taken, err = r.store.Adopt(ctx, id, r.process)
		} else {
			d, taken, err = r.store.Claim(ctx, id, r.process)
		}
		if err != nil {
			log.Warn().Str("delivery", id).Err(err).Msg("A message of a bot could not be taken up")
			continue
		}
		if taken {
			r.take(ctx, d)
		}
	}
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
	for _, f := range ours {
		select {
		case <-f.over:
		case <-wait.C:
			log.Warn().Str("profile", name).Msg("Messages of the bots of a profile were still followed as its folder moved")
			return nil
		}
	}
	return nil
}

// Lets go of what is followed here once the loop stopped, as icebath stops or as the service goes down: each follow left, a while waited
// for them to end, and every claim of this icebath let go, so what still waits is taken up by the next icebath that looks
func (r *Relay) Close() error {
	r.release()
	return nil
}

// How often a stop of the relay looks whether what it followed ended
const leavePoll = 50 * time.Millisecond

// Leaves every follow, waits a while for them to end, and lets go of every claim of this icebath
func (r *Relay) release() {
	r.mu.Lock()
	followed := make([]*follow, 0, len(r.following))
	for _, f := range r.following {
		followed = append(followed, f)
	}
	r.mu.Unlock()
	for _, f := range followed {
		f.leave()
	}
	// Each follow drops itself from what is followed as it ends
	for deadline := time.Now().Add(closeWait); ; time.Sleep(leavePoll) {
		r.mu.Lock()
		left := len(r.following)
		r.mu.Unlock()
		if left == 0 {
			break
		}
		if !time.Now().Before(deadline) {
			log.Warn().Int("followed", left).Msg("Messages of the bots were still followed as their relay stopped")
			break
		}
	}
	if err := r.store.Leave(context.Background(), r.process); err != nil {
		log.Debug().Err(err).Msg("The claims of this icebath on the messages of the bots were not let go as the relay stopped")
	}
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
