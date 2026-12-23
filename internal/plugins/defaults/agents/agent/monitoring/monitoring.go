package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
	agenttools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// Event names for agent nudges and provider outage recovery.
const (
	nudged    = "icebath.agent.nudge"
	recovered = "icebath.agent.recovery"
)

var (
	// Reasons an incomplete reply was prompted to continue.
	nudges = []string{server.NudgePromise, server.NudgeTrailing, server.NudgePlan, server.NudgeFragment, server.NudgeVerify, server.NudgeHook}
	// Provider failure types and wait outcomes.
	failures = []string{server.FailureOverloaded, server.FailureOutage, server.FailureLimited, server.FailureUnreached}
	outcomes = []string{server.OutcomeRecovered, server.OutcomeGaveUp, server.OutcomeStopped}
)

type measures struct {
	config *config.Config
	agent  *server.Agent
}

// Register registers agent session metrics, nudge events, and provider recovery events.
func Register(registry *monitoring.Registry, cfg *config.Config, agent *server.Agent, hints *agenttools.Hints) {
	registry.Register(measures{config: cfg, agent: agent})
	hinted(registry, hints)
	footing(registry, agent)
	speeding(registry, agent)
	switching(registry, agent)
	blanking(registry, agent)
	diverging(registry, agent)
	agent.Nudging(func(n server.Nudged) {
		if host := registry.Host(); host != nil {
			host.Tell(monitoring.Event{Name: nudged, Labels: map[string]string{"profile": n.Profile, "kind": n.Kind}})
		}
	})
	agent.Outlasting(func(o server.Outlasted) {
		if host := registry.Host(); host != nil {
			cause := monitoring.Unknown
			switch o.Failure {
			case server.FailureLimited:
				cause = monitoring.RateLimited
			case server.FailureUnreached:
				cause = monitoring.NetworkError
			}
			host.Tell(monitoring.Event{Name: recovered, Cause: cause, Labels: map[string]string{"profile": o.Profile, "failure": o.Failure,
				"outcome": o.Outcome}, Values: map[string]float64{"waits": float64(o.Waits), "waited": o.Waited.Seconds()}})
		}
	})
}

func (measures) Happenings() []monitoring.Happening {
	named := monitoring.Label{Name: "profile", Opaque: true}
	return []monitoring.Happening{
		{Name: nudged, About: "A reply was prompted to continue working or verify modified files", Severity: monitoring.Info,
			Labels: []monitoring.Label{named, {Name: "kind", Values: nudges}}},
		{Name: recovered, About: "The agent stopped waiting on a provider that failed all retries and fallbacks", Severity: monitoring.Warning,
			Labels: []monitoring.Label{named, {Name: "failure", Values: failures}, {Name: "outcome", Values: outcomes}},
			Values: []string{"waits", "waited"}},
	}
}

// Open sessions grouped by profile, cached per metrics collection pass.
func (m measures) live(ctx context.Context) map[string][]*agentv1.LiveSession {
	return monitoring.Shared(ctx, "agent.live", func() map[string][]*agentv1.LiveSession {
		names, err := profile.Names(m.config)
		if err != nil {
			return nil
		}
		out := map[string][]*agentv1.LiveSession{}
		for _, name := range names {
			if live := m.agent.Live(name); len(live) > 0 {
				out[name] = live
			}
		}
		return out
	})
}

// Sums count across open sessions for each profile.
func (m measures) each(count func(*agentv1.LiveSession) int) func(ctx context.Context) []monitoring.Point {
	return func(ctx context.Context) []monitoring.Point {
		var out []monitoring.Point
		for name, live := range m.live(ctx) {
			n := 0
			for _, session := range live {
				n += count(session)
			}
			out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(n)})
		}
		return out
	}
}

// Returns 1 when on is true, 0 otherwise.
func one(on bool) int {
	if on {
		return 1
	}
	return 0
}

func (m measures) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "profile", Opaque: true}}
	return []monitoring.Metric{
		{Name: "icebath.sessions.open", About: "Open agent sessions", Unit: "{session}", Kind: monitoring.Gauge, Labels: labels,
			Read: m.each(func(*agentv1.LiveSession) int { return 1 })},
		{Name: "icebath.sessions.busy", About: "Sessions with a running agent reply", Unit: "{session}", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(s *agentv1.LiveSession) int { return one(s.GetBusy()) })},
		{Name: "icebath.sessions.waiting", About: "Sessions waiting for user input", Unit: "{session}", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(s *agentv1.LiveSession) int { return one(s.GetWaiting()) })},
		{Name: "icebath.sessions.watchers", About: "Client windows and chats watching open sessions", Unit: "{watcher}",
			Kind: monitoring.Gauge, Labels: labels, Read: m.each(func(s *agentv1.LiveSession) int { return int(s.GetWatchers()) })},
		{Name: "icebath.agent.nudges", About: "Replies prompted to continue or verify changes, by reason", Unit: "{reply}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "kind", Values: nudges}}, From: nudged},
		{Name: "icebath.agent.outages", About: "Sessions waiting on a provider that failed all retries and fallbacks", Unit: "{session}",
			Kind: monitoring.Gauge, Labels: labels, Read: m.outages},
		{Name: "icebath.agent.recoveries", About: "Completed waits for failing providers, by failure cause and outcome", Unit: "{recovery}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "failure", Values: failures},
				{Name: "outcome", Values: outcomes}}, From: recovered},
		{Name: "icebath.agent.recovery.duration", About: "Total time spent waiting on failing providers", Unit: "s",
			Kind: monitoring.Histogram, Labels: []monitoring.Label{{Name: "failure", Values: failures}, {Name: "outcome", Values: outcomes}},
			From: recovered, Value: "waited"},
	}
}

// Counts sessions currently waiting on a failing provider per profile.
func (m measures) outages(context.Context) []monitoring.Point {
	counts := map[string]int{}
	for _, outage := range m.agent.Outages("") {
		counts[outage.Profile]++
	}
	out := make([]monitoring.Point, 0, len(counts))
	for name, n := range counts {
		out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(n)})
	}
	return out
}
