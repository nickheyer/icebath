package meet

import (
	"context"
	"os"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Name is the service identifier.
const Name = "meet"

// Source identifies summary deliveries from Google Meet.
const Source = "meet"

// Polling interval for queued calls and pending summaries.
const look = 2 * time.Second

// Maximum time allowed per summary generation attempt.
const summaryLimit = 5 * time.Minute

func (m *Meet) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Google Meet"}}
}

// Service returns the runner service definition for Google Meet.
func (m *Meet) Service() runner.Service {
	return runner.Service{Name: Name, Title: "Google Meet", About: "Manages requested Google Meet bot calls and summaries",
		Limit: 20 * time.Second}
}

// Start polls for queued calls and pending summaries until ctx is canceled, handing off active calls to icebath server on shutdown if running.
func (m *Meet) Start(ctx context.Context, _ *runner.Runner) error {
	err := runner.Every(ctx, func() time.Duration { return look }, func(ctx context.Context) error {
		m.looked(ctx)
		return nil
	})
	m.stopAll()
	return err
}

// Reports whether the Meet service is running inside icebath server.
func (m *Meet) serving() bool {
	for _, standing := range m.host.Here() {
		if standing.Name == Name {
			return standing.Server
		}
	}
	return false
}

// Reports whether a separate icebath server process is running the Meet service.
func (m *Meet) serverRuns() bool {
	for _, standing := range m.host.Services() {
		if standing.Name == Name && standing.Server && standing.Elsewhere && standing.Up {
			return true
		}
	}
	return false
}

// Processes pending summaries and starts waiting calls for eligible profiles.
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
		// Skip profiles currently locked by shutdown or rename operations.
		if driving || !server && (!m.host.Uses(name) || elsewhere) || m.host.Held(name) != "" {
			continue
		}
		release, free, err := fsx.TryLock(lockPath(cfg))
		if err != nil || !free {
			continue
		}
		m.begin(ctx, cfg, ask, release, server)
	}
}

// Launches a goroutine to drive the call while holding the profile lock.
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

// Finalizes a finished call, returning it to Waiting on server handover or marking it Left.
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
	// Append termination reason to non-empty transcripts.
	if st := r.bot.status(); st.Lines > 0 {
		appendLine(TranscriptPath(cfg, st.ID), "["+st.Ended.Format("15:04:05")+"] (the bot left the call: "+reason+")")
	}
	if current, ok := active(cfg); ok && current.ID == r.bot.ask.ID {
		if err := os.Remove(activePath(cfg)); err != nil && !os.IsNotExist(err) {
			log.Warn().Err(err).Msg("Failed to remove active Google Meet call marker")
		}
	}
	m.tell(Happened{Kind: HappenedLeft, Profile: cfg.Profile(), Reason: reason})
}

// Cancels all active calls and waits for call runners and summary tasks to exit.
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

// Marks orphaned, non-active calls as ReasonForgotten when the call lock is free.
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
	// Acquire the call lock to ensure no runner is active while updating stale calls.
	release, free, err := fsx.TryLock(lockPath(cfg))
	if err != nil || !free {
		return
	}
	defer release()
	for _, st := range stale {
		st.State, st.Reason, st.Ended = Left, ReasonForgotten, time.Now()
		st.SummaryOwed = st.Summary && st.Lines > 0
		if err := writeJSON(statusPath(cfg, st.ID), st); err != nil {
			log.Warn().Err(err).Str("call", st.ID).Msg("Failed to mark abandoned Google Meet call as ended")
			continue
		}
		m.tell(Happened{Kind: HappenedLeft, Profile: cfg.Profile(), Reason: ReasonForgotten})
	}
}

// Spawns deduplicated summary jobs for finished calls with pending summaries.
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
