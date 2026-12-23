package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

type measures struct {
	config   *config.Config
	sessions *sessions.Sessions
}

// Register registers session count, message count, and store size gauges.
func Register(host *monitoring.Monitoring, cfg *config.Config, s *sessions.Sessions) {
	host.Register(measures{config: cfg, sessions: s})
}

// stats fetches per-profile store statistics once per collection cycle.
func (m measures) stats(ctx context.Context) map[string]*sessionsv1.StatsResponse {
	return monitoring.Shared(ctx, "sessions.stats", func() map[string]*sessionsv1.StatsResponse {
		names, err := profile.Names(m.config)
		if err != nil {
			return nil
		}
		out := map[string]*sessionsv1.StatsResponse{}
		for _, name := range names {
			cfg := m.config.In(name)
			store, err := m.sessions.Of(cfg)
			if err != nil {
				continue
			}
			if stats, err := store.Stats(ctx, name); err == nil {
				out[name] = stats
			}
		}
		return out
	})
}

func (m measures) Metrics() []monitoring.Metric {
	profiled := []monitoring.Label{{Name: "profile", Opaque: true}}
	each := func(read func(*sessionsv1.StatsResponse) int64) func(ctx context.Context) []monitoring.Point {
		return func(ctx context.Context) []monitoring.Point {
			var out []monitoring.Point
			for name, stats := range m.stats(ctx) {
				out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(read(stats))})
			}
			return out
		}
	}
	return []monitoring.Metric{
		{Name: "icebath.sessions", About: "Sessions per profile", Unit: "{session}", Kind: monitoring.Gauge, Labels: profiled,
			Read: each((*sessionsv1.StatsResponse).GetSessions)},
		{Name: "icebath.sessions.messages", About: "Session messages per profile", Unit: "{message}", Kind: monitoring.Gauge,
			Labels: profiled, Read: each((*sessionsv1.StatsResponse).GetMessages)},
		{Name: "icebath.sessions.store.size", About: "Session store size on disk", Unit: "By", Kind: monitoring.Gauge,
			Read: func(ctx context.Context) []monitoring.Point {
				// Deduplicate shared store paths so multi-profile stores are counted once.
				sizes := map[string]int64{}
				for _, stats := range m.stats(ctx) {
					sizes[stats.GetPath()] = stats.GetBytes()
				}
				var total int64
				for _, size := range sizes {
					total += size
				}
				return []monitoring.Point{{Value: float64(total)}}
			}},
		{Name: "icebath.sessions.store.open_failures", About: "Consecutive failed opens of the session store, 0 while it opens normally",
			Unit: "{failure}", Kind: monitoring.Gauge, Read: func(context.Context) []monitoring.Point {
				store, err := m.sessions.Current()
				if err != nil {
					return nil
				}
				opener, ok := store.(sessions.Opener)
				if !ok {
					return nil
				}
				return []monitoring.Point{{Value: float64(opener.Opening().Failures)}}
			}},
	}
}
