package monitoring

import (
	"context"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// look is the polling interval for service state transition events.
const look = 2 * time.Second

// Runner metric and event names.
const (
	died      = "icebath.service.died"
	started   = "icebath.service.started"
	gone      = "icebath.service.gone"
	unready   = "icebath.service.unready"
	ready     = "icebath.service.ready"
	held      = "icebath.service.held"
	runEnded  = "icebath.run.ended"
	runFailed = "icebath.run.failed"
	delivered = "icebath.delivery.ended"
	undone    = "icebath.delivery.failed"
)

// Metric label value sets for run outcomes, service endings, and delivery outcomes.
var (
	outcomes = []string{runner.Done, runner.Failed, runner.Stopped, runner.Interrupted}
	ends     = []string{runner.EndStopped, runner.EndReturned, runner.EndFailed, runner.EndPanicked, runner.EndDown}
	settles  = []string{"delivered", "failed", "unknown"}
)

type measures struct {
	runner *runner.Runner
	host   *monitoring.Monitoring
}

// Register registers runner metrics, events, and run/delivery observers with monitoring.
func Register(host *monitoring.Monitoring, rn *runner.Runner) {
	m := measures{runner: rn, host: host}
	host.Register(m)
	rn.Register(m)
}

// Sources returns nil because monitoring observes runs started by other registrants.
func (measures) Sources() []runner.Source {
	return nil
}

// here caches the local service status snapshot within a single metric collection cycle.
func (m measures) here(ctx context.Context) []runner.Standing {
	return monitoring.Shared(ctx, "runner.here", m.runner.Here)
}

// load caches the runner load snapshot within a single metric collection cycle.
func (m measures) load(ctx context.Context) runner.Load {
	return monitoring.Shared(ctx, "runner.load", m.runner.Load)
}

// each builds metric points across all local services using read.
func (m measures) each(read func(runner.Standing) float64) func(ctx context.Context) []monitoring.Point {
	return func(ctx context.Context) []monitoring.Point {
		var out []monitoring.Point
		for _, standing := range m.here(ctx) {
			out = append(out, monitoring.Point{Labels: map[string]string{"service": standing.Name}, Value: read(standing)})
		}
		return out
	}
}

// flag converts a boolean to 1 or 0 for gauge metrics.
func flag(on bool) float64 {
	if on {
		return 1
	}
	return 0
}

// byProfile builds per-profile gauge points from counts.
func byProfile(counts map[string]int) []monitoring.Point {
	var out []monitoring.Point
	for profile, count := range counts {
		out = append(out, monitoring.Point{Labels: map[string]string{"profile": profile}, Value: float64(count)})
	}
	return out
}

func (m measures) Metrics() []monitoring.Metric {
	service := []monitoring.Label{{Name: "service"}}
	profile := monitoring.Label{Name: "profile", Opaque: true}
	return []monitoring.Metric{
		{Name: "icebath.service.up", About: "Running services in this icebath process", Unit: "1", Kind: monitoring.Gauge, Labels: service,
			Read: m.each(func(s runner.Standing) float64 { return flag(s.Up && !s.Stopping) })},
		{Name: "icebath.service.ready", About: "Ready services in this icebath process", Unit: "1", Kind: monitoring.Gauge,
			Labels: service, Read: m.each(func(s runner.Standing) float64 { return flag(s.Ready) })},
		{Name: "icebath.service.wanted", About: "Services configured to run in this icebath process", Unit: "1", Kind: monitoring.Gauge, Labels: service,
			Read: m.each(func(s runner.Standing) float64 { return flag(s.Wanted) })},
		{Name: "icebath.service.held", About: "Services stopped by user", Unit: "1", Kind: monitoring.Gauge, Labels: service,
			Read: m.each(func(s runner.Standing) float64 { return flag(s.Held) })},
		{Name: "icebath.service.gone", About: "Services permanently stopped until started manually", Unit: "1", Kind: monitoring.Gauge,
			Labels: service, Read: m.each(func(s runner.Standing) float64 { return flag(s.Gone != "") })},
		{Name: "icebath.service.unwell", About: "Unhealthy services (wanted but not ready, or permanently stopped)", Unit: "1",
			Kind: monitoring.Gauge, Labels: service, Read: m.each(func(s runner.Standing) float64 { return flag(s.Unwell() != "") })},
		{Name: "icebath.service.starts", About: "Service starts since process startup", Unit: "{start}",
			Kind: monitoring.Counter, Labels: service, Read: m.each(func(s runner.Standing) float64 { return float64(s.Starts) })},
		{Name: "icebath.service.deaths", About: "Service crashes since process startup", Unit: "{death}",
			Kind: monitoring.Counter, Labels: service, Read: m.each(func(s runner.Standing) float64 { return float64(s.Deaths) })},
		{Name: "icebath.service.failing", About: "Consecutive service crashes within 10s of startup", Unit: "{death}",
			Kind: monitoring.Gauge, Labels: service, Read: m.each(func(s runner.Standing) float64 { return float64(s.Failing) })},
		{Name: "icebath.runs.live", About: "Active unattended runs in this icebath process, by source and profile", Unit: "{run}",
			Kind: monitoring.Gauge, Labels: []monitoring.Label{{Name: "source"}, profile},
			Read: func(ctx context.Context) []monitoring.Point {
				counts := map[[2]string]int{}
				for _, record := range m.load(ctx).Runs {
					counts[[2]string{record.Source, record.Profile}]++
				}
				var out []monitoring.Point
				for key, count := range counts {
					out = append(out, monitoring.Point{Labels: map[string]string{"source": key[0], "profile": key[1]}, Value: float64(count)})
				}
				return out
			}},
		{Name: "icebath.runs.background", About: "Active background tasks, such as pre-run job scripts", Unit: "{task}",
			Kind: monitoring.Gauge, Labels: []monitoring.Label{profile},
			Read: func(ctx context.Context) []monitoring.Point { return byProfile(m.load(ctx).Busy) }},
		{Name: "icebath.deliveries.waiting", About: "Pending deliveries awaiting retry", Unit: "{delivery}", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{profile},
			Read:   func(ctx context.Context) []monitoring.Point { return byProfile(m.load(ctx).Retrying) }},
		{Name: "icebath.runs.ended", About: "Completed runs by source, outcome, and failure cause", Unit: "{run}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{{Name: "source"}, {Name: "outcome", Values: outcomes}, {Name: monitoring.CauseLabel,
				Values: monitoring.Causes}}, From: runEnded},
		{Name: "icebath.runs.duration", About: "Duration of completed runs by source and outcome", Unit: "s",
			Kind: monitoring.Histogram, Labels: []monitoring.Label{{Name: "source"}, {Name: "outcome", Values: outcomes}}, From: runEnded,
			Value: "duration"},
		{Name: "icebath.deliveries.ended", About: "Completed or abandoned deliveries by target kind", Unit: "{delivery}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "kind"}, {Name: "outcome", Values: settles}}, From: delivered},
		{Name: "icebath.runs.attempts", About: "Run and delivery attempts over the last 24 hours by kind and status",
			Unit: "{attempt}", Kind: monitoring.Gauge, Labels: []monitoring.Label{{Name: "kind", Values: []string{runner.KindRun,
				runner.KindDelivery}}, {Name: "status", Values: statuses}, profile}, Read: m.attempts},
	}
}

// statuses lists all ledger attempt statuses.
var statuses = []string{runner.AttemptClaimed, runner.AttemptRunning, runner.AttemptCompleted, runner.AttemptFailed, runner.AttemptCancelled,
	runner.AttemptInterrupted, runner.AttemptUnknown, runner.AttemptMissed}

// attempts tallies 24-hour ledger attempts across profiles claimed by this runner.
func (m measures) attempts(context.Context) []monitoring.Point {
	var out []monitoring.Point
	since := time.Now().Add(-24 * time.Hour)
	for _, profile := range m.runner.ClaimedProfiles() {
		counts, err := m.runner.Tally(profile, since)
		if err != nil {
			continue
		}
		for key, count := range counts {
			out = append(out, monitoring.Point{Labels: map[string]string{"kind": key[0], "status": key[1], "profile": profile},
				Value: float64(count)})
		}
	}
	return out
}

func (measures) Happenings() []monitoring.Happening {
	service := []monitoring.Label{{Name: "service"}}
	run := []monitoring.Label{{Name: "source"}, {Name: "outcome", Values: outcomes}, {Name: "profile", Opaque: true}}
	delivery := []monitoring.Label{{Name: "kind"}, {Name: "outcome", Values: settles}, {Name: "source"}}
	return []monitoring.Happening{
		{Name: died, About: "Service crashed and scheduled for restart", Severity: monitoring.Error,
			Labels: append(service, monitoring.Label{Name: "kind", Values: ends}), Values: []string{"ran", "failing"}},
		{Name: started, About: "Service restarted after stopping or crashing", Severity: monitoring.Info, Labels: service},
		{Name: gone, About: "Service stopped permanently until started manually", Severity: monitoring.Error, Labels: service},
		{Name: unready, About: "Service is no longer ready", Severity: monitoring.Warning, Labels: service},
		{Name: ready, About: "Service became ready again", Severity: monitoring.Info, Labels: service},
		{Name: held, About: "Service stopped by user", Severity: monitoring.Warning, Labels: service},
		{Name: runEnded, About: "Unattended run ended", Severity: monitoring.Info, Labels: run, Values: []string{"duration"}},
		{Name: runFailed, About: "Unattended run failed", Severity: monitoring.Error, Labels: run, Values: []string{"duration"}},
		{Name: delivered, About: "Delivery succeeded or was abandoned", Severity: monitoring.Info, Labels: delivery,
			Values: []string{"tries"}},
		{Name: undone, About: "Delivery failed", Severity: monitoring.Warning, Labels: delivery,
			Values: []string{"tries"}},
	}
}

// Ended emits run completion and failure monitoring events.
func (m measures) Ended(record runner.Record) {
	labels := map[string]string{"source": record.Source, "outcome": record.State, "profile": record.Profile}
	values := map[string]float64{"duration": record.Ended.Sub(record.Started).Seconds()}
	event := monitoring.Event{Name: runEnded, Labels: labels, Values: values, At: record.Ended}
	if record.State != runner.Done {
		event.Cause = monitoring.Classify(record.Reply.Failure)
	}
	m.host.Tell(event)
	if record.State == runner.Failed {
		event.Name = runFailed
		m.host.Tell(event)
	}
}

// Delivered emits delivery outcome monitoring events using only the target kind (never the full address).
func (m measures) Delivered(source string, sending runner.Sending) {
	kind, _, _ := strings.Cut(sending.Address, ":")
	labels := map[string]string{"kind": strings.ToLower(strings.TrimSpace(kind)), "source": source, "outcome": "delivered"}
	event := monitoring.Event{Name: delivered, Labels: labels, Values: map[string]float64{"tries": float64(sending.Tries)}}
	switch {
	case sending.Unknown:
		labels["outcome"] = "unknown"
		event.Cause = monitoring.Interrupted
	case !sending.Delivered:
		labels["outcome"] = "failed"
		event.Cause = monitoring.Classify(sending.Err)
	}
	m.host.Tell(event)
	if !sending.Delivered {
		event.Name = undone
		m.host.Tell(event)
	}
}

// Watch polls local services every 2 seconds and emits events for crashes, restarts, fatal stops, readiness transitions, and manual stops.
func (m measures) Watch(ctx context.Context, tell func(monitoring.Event)) {
	last := map[string]runner.Standing{}
	// Track services that have become ready at least once so initial startup readiness does not emit an event.
	wasReady := map[string]bool{}
	first := true
	for {
		for _, now := range m.runner.Here() {
			before, seen := last[now.Name]
			last[now.Name] = now
			again := now.Ready && wasReady[now.Name]
			if now.Ready {
				wasReady[now.Name] = true
			}
			if first || !seen {
				continue
			}
			labels := map[string]string{"service": now.Name}
			if now.Deaths > before.Deaths {
				tell(monitoring.Event{Name: died, Cause: monitoring.Classify(now.Last.Cause),
					Labels: map[string]string{"service": now.Name, "kind": now.Last.Kind},
					Values: map[string]float64{"ran": now.Last.Ran.Seconds(), "failing": float64(now.Failing)}})
			}
			if now.Starts > before.Starts && before.Starts > 0 {
				tell(monitoring.Event{Name: started, Labels: labels})
			}
			if now.Gone != "" && before.Gone == "" {
				tell(monitoring.Event{Name: gone, Cause: monitoring.Classify(now.Gone), Labels: labels})
			}
			if now.Held && !before.Held {
				tell(monitoring.Event{Name: held, Cause: monitoring.Stopped, Labels: labels})
			}
			switch {
			case before.Ready && !now.Ready && now.Up && !now.Stopping:
				tell(monitoring.Event{Name: unready, Cause: monitoring.Classify(now.Unready), Labels: labels})
			case !before.Ready && again:
				tell(monitoring.Event{Name: ready, Labels: labels})
			}
		}
		first = false
		timer := time.NewTimer(look)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
