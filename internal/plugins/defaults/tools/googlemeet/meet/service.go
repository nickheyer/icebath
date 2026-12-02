package meet

import (
	"context"
	"os"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Name of the service, which a person controls it by
const Name = "meet"

// Source the deliveries of summaries name
const Source = "meet"

// How often the service looks for calls to take up
const look = 2 * time.Second

// Longest a summary takes before it is tried again at a later look
const summaryLimit = 5 * time.Minute

func (m *Meet) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Google Meet"}}
}

// The calls as a service of this icebath
func (m *Meet) Service() runner.Service {
	return runner.Service{Name: Name, Title: "Google Meet", About: "Sits in the Google Meet calls the profiles asked the bot into",
		Limit: 20 * time.Second}
}

// Takes up the calls the profiles want, every two seconds, until the context ends: then each call this icebath drives is handed over to
// icebath server when it runs the service and this is a window, else left; owed summaries go out at the next look of any icebath
func (m *Meet) Start(ctx context.Context, _ *runner.Runner) error {
	err := runner.Every(ctx, func() time.Duration { return look }, func(ctx context.Context) error {
		m.looked(ctx)
		return nil
	})
	m.stopAll()
	return err
}

// Whether this process is icebath server
func (m *Meet) serving() bool {
	for _, standing := range m.host.Here() {
		if standing.Name == Name {
			return standing.Server
		}
	}
	return false
}

// Whether icebath server, another process of this computer, runs the service now
func (m *Meet) serverRuns() bool {
	for _, standing := range m.host.Services() {
		if standing.Name == Name && standing.Server && standing.Elsewhere && standing.Up {
			return true
		}
	}
	return false
}

// One look: the summaries owed made, and every call a profile wants taken up when this icebath may: icebath server takes any whose lock
// is free, a window its own profile's alone and only while icebath server does not run the service
func (m *Meet) looked(ctx context.Context) {
	names, err := profile.Names(m.config)
	if err != nil {
		return
	}
	server, elsewhere := m.serving(), m.serverRuns()
	for _, name := range names {
		cfg := m.config.In(name)
		m.forget(cfg)
		m.settle(ctx, cfg)
		m.follow(ctx, cfg)
		ask, ok := active(cfg)
		if !ok {
			continue
		}
		m.mu.Lock()
		_, driving := m.bots[name]
		m.mu.Unlock()
		// A call of a profile a stop of icebath holds is taken up once the stop is lifted
		if driving || !server && (name != m.config.Profile() || elsewhere) || m.host.Held(name) != "" {
			continue
		}
		release, free, err := fsx.TryLock(lockPath(cfg))
		if err != nil || !free {
			continue
		}
		m.begin(ctx, cfg, ask, release, server)
	}
}

// Starts driving the call in this process, as work of the runner that holds the profile from a rename or a delete while the call goes on;
// it ends as the service stops or icebath does
func (m *Meet) begin(ctx context.Context, cfg *config.Config, ask Ask, release func(), server bool) {
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r := &running{bot: &bot{m: m, cfg: cfg, ask: ask}, cancel: cancel, done: make(chan struct{}), release: release}
	m.mu.Lock()
	m.bots[cfg.Profile()] = r
	m.mu.Unlock()
	m.work.Add(1)
	m.host.Go(cfg.Profile(), func(stopping context.Context) {
		defer m.work.Done()
		defer close(r.done)
		stop := context.AfterFunc(stopping, cancel)
		defer stop()
		reason := r.bot.run(runCtx, server)
		m.ended(cfg, r, reason)
	})
}

// A call this icebath drove stopped: handed over to icebath server when this window stopped while the server runs the service, its lock
// let go and nothing else; else ended for its reason, the profile's wish for it forgotten, its summary owed when it heard anything
func (m *Meet) ended(cfg *config.Config, r *running, reason string) {
	defer func() {
		m.mu.Lock()
		delete(m.bots, cfg.Profile())
		m.mu.Unlock()
		r.release()
	}()
	if reason == ReasonStopped && (r.handover.Load() || !m.serving() && m.serverRuns()) {
		r.bot.set(func(st *Status) { st.State, st.PID, st.Server = Waiting, 0, false })
		return
	}
	r.bot.set(func(st *Status) {
		st.State, st.Reason, st.Ended = Left, reason, time.Now()
		st.SummaryOwed = st.Summary && st.Lines > 0
	})
	// The transcript ends saying why the bot left
	if st := r.bot.status(); st.Lines > 0 {
		appendLine(TranscriptPath(cfg, st.ID), "["+st.Ended.Format("15:04:05")+"] (the bot left the call: "+reason+")")
	}
	if current, ok := active(cfg); ok && current.ID == r.bot.ask.ID {
		if err := os.Remove(activePath(cfg)); err != nil && !os.IsNotExist(err) {
			log.Warn().Err(err).Msg("The Google Meet call that ended could not be forgotten")
		}
	}
	m.tell(Happened{Kind: HappenedLeft, Profile: cfg.Profile(), Reason: reason})
}

// Ends every call this icebath drives as it stops, handed over to icebath server when this is a window and the server runs the service,
// and waits for them and the summaries being made
func (m *Meet) stopAll() {
	handover := !m.serving() && m.serverRuns()
	m.mu.Lock()
	list := make([]*running, 0, len(m.bots))
	for _, r := range m.bots {
		list = append(list, r)
	}
	m.mu.Unlock()
	for _, r := range list {
		r.handover.Store(handover)
		r.cancel()
	}
	m.work.Wait()
}

// Ends the calls of the profile that nothing runs and nobody wants any more, such as one asked for and replaced before an icebath took it
// up, or one whose icebath died in it: each said to be forgotten, its summary owed when it heard anything
func (m *Meet) forget(cfg *config.Config) {
	wanted, _ := active(cfg)
	var stale []Status
	for _, id := range calls(cfg) {
		if st, ok := status(cfg, id); ok && st.State != Left && id != wanted.ID {
			stale = append(stale, st)
		}
	}
	if len(stale) == 0 {
		return
	}
	// Nothing drives a call of the profile while its lock is free, and nothing starts to while it is held here
	release, free, err := fsx.TryLock(lockPath(cfg))
	if err != nil || !free {
		return
	}
	defer release()
	for _, st := range stale {
		st.State, st.Reason, st.Ended = Left, ReasonForgotten, time.Now()
		st.SummaryOwed = st.Summary && st.Lines > 0
		if err := writeJSON(statusPath(cfg, st.ID), st); err != nil {
			log.Warn().Err(err).Str("call", st.ID).Msg("A Google Meet call nothing runs any more could not be said to be over")
			continue
		}
		m.tell(Happened{Kind: HappenedLeft, Profile: cfg.Profile(), Reason: ReasonForgotten})
	}
}

// Makes the summaries the profile's calls owe that nothing makes now, each once at a time
func (m *Meet) settle(ctx context.Context, cfg *config.Config) {
	for _, id := range calls(cfg) {
		st, ok := status(cfg, id)
		if !ok || !st.SummaryOwed || st.State != Left {
			continue
		}
		key := cfg.Profile() + "/" + id
		m.mu.Lock()
		busy := m.summarizing[key]
		m.summarizing[key] = true
		m.mu.Unlock()
		if busy {
			continue
		}
		release, free, err := fsx.TryLock(callDir(cfg, id) + string(os.PathSeparator) + "summary.lock")
		if err != nil || !free {
			m.mu.Lock()
			delete(m.summarizing, key)
			m.mu.Unlock()
			continue
		}
		m.work.Go(func() {
			defer func() {
				release()
				m.mu.Lock()
				delete(m.summarizing, key)
				m.mu.Unlock()
			}()
			summaryCtx, cancel := context.WithTimeout(ctx, summaryLimit)
			defer cancel()
			m.summarize(summaryCtx, cfg, id)
		})
	}
}
