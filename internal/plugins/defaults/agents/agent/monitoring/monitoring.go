package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	agenttools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/tools"
	"github.com/nickheyer/icebath/v2/internal/profile"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// Names of the events of a reply the agent sent back to work, and of the end of its waits for a failing provider
const (
	nudged    = "icebath.agent.nudge"
	recovered = "icebath.agent.recovery"
)

var (
	// Why a reply was sent back to work, as the event names it
	nudges = []string{server.NudgePromise, server.NudgeTrailing, server.NudgePlan, server.NudgeFragment, server.NudgeVerify, server.NudgeHook}
	// What failed while the agent waited, and how its waits ended
	failures = []string{server.FailureOverloaded, server.FailureOutage, server.FailureLimited, server.FailureUnreached}
	outcomes = []string{server.OutcomeRecovered, server.OutcomeGaveUp, server.OutcomeStopped}
)

type measures struct {
	config *config.Config
	agent  *server.Agent
}

// What the agent measures of the sessions it holds open: how many each profile has, those with a reply running, those that wait on the
// person or on a failing provider, and the windows that watch them. And each reply it sends back to work and each end of its waits for a
// failing provider, told as events as they happen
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
		{Name: nudged, About: "A reply was sent back to work, or to check the files it changed", Severity: monitoring.Info,
			Labels: []monitoring.Label{named, {Name: "kind", Values: nudges}}},
		{Name: recovered, About: "The agent stopped waiting for a provider that failed after every retry and fallback", Severity: monitoring.Warning,
			Labels: []monitoring.Label{named, {Name: "failure", Values: failures}, {Name: "outcome", Values: outcomes}},
			Values: []string{"waits", "waited"}},
	}
}

// The sessions the agent holds open, by profile, read once for every measure of a collection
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

// A measure of each profile, counting its open sessions that count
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

// One for true, zero for false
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
		{Name: "icebath.sessions.waiting", About: "Sessions that wait on the user for an answer", Unit: "{session}", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(s *agentv1.LiveSession) int { return one(s.GetWaiting()) })},
		{Name: "icebath.sessions.watchers", About: "Windows and chats that watch the open sessions", Unit: "{watcher}", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(s *agentv1.LiveSession) int { return int(s.GetWatchers()) })},
		{Name: "icebath.agent.nudges", About: "Replies sent back to work, or to check the files they changed, by why", Unit: "{reply}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "kind", Values: nudges}}, From: nudged},
		{Name: "icebath.agent.outages", About: "Sessions that wait for a provider that failed after every retry and fallback", Unit: "{session}",
			Kind: monitoring.Gauge, Labels: labels, Read: m.outages},
		{Name: "icebath.agent.recoveries", About: "Waits for a failing provider that ended, by what failed and how they ended", Unit: "{recovery}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "failure", Values: failures},
				{Name: "outcome", Values: outcomes}}, From: recovered},
		{Name: "icebath.agent.recovery.duration", About: "How long the agent waited for a failing provider in all", Unit: "s",
			Kind: monitoring.Histogram, Labels: []monitoring.Label{{Name: "failure", Values: failures}, {Name: "outcome", Values: outcomes}},
			From: recovered, Value: "waited"},
	}
}

// Sessions of each profile that wait for a failing provider now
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
