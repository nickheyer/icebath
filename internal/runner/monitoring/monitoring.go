package monitoring

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// How often the services are looked at for what changed
const look = 2 * time.Second

// Kinds of event of the runner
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

// How runs end and deliveries settle, as their labels name them
var (
	outcomes = []string{runner.Done, runner.Failed, runner.Stopped, runner.Interrupted}
	ends     = []string{runner.EndStopped, runner.EndReturned, runner.EndFailed, runner.EndPanicked, runner.EndDown}
	settles  = []string{"delivered", "failed", "unknown"}
)

type measures struct {
	runner *runner.Runner
	host   *monitoring.Monitoring
}

// What the runner measures of itself and tells of: its services, the runs going on and how those that ended ended, the work in the
// background and the deliveries waiting; told of each run that ended and each delivery that settled, as a follower of the runs
func Register(host *monitoring.Monitoring, rn *runner.Runner) {
	m := measures{runner: rn, host: host}
	host.Register(m)
	rn.Register(m)
}

// Runs started: none, it follows the runs others start
func (measures) Sources() []runner.Source {
	return nil
}

// The services of this icebath as they stand, read once for every measure of a collection
func (m measures) here(ctx context.Context) []runner.Standing {
	return monitoring.Shared(ctx, "runner.here", m.runner.Here)
}

// The runs and work of this icebath, read once for every measure of a collection
func (m measures) load(ctx context.Context) runner.Load {
	return monitoring.Shared(ctx, "runner.load", m.runner.Load)
}

// A measure of each service, its value read from how it stands
func (m measures) each(read func(runner.Standing) float64) func(ctx context.Context) []monitoring.Point {
	return func(ctx context.Context) []monitoring.Point {
		var out []monitoring.Point
		for _, standing := range m.here(ctx) {
			out = append(out, monitoring.Point{Labels: map[string]string{"service": standing.Name}, Value: read(standing)})
		}
		return out
	}
}

// One for true, zero for false
func flag(on bool) float64 {
	if on {
		return 1
	}
	return 0
}

// A measure of each profile, its value read from a count by profile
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
		{Name: "icebath.service.up", About: "Services of this icebath with a run going on", Unit: "1", Kind: monitoring.Gauge, Labels: service,
			Read: m.each(func(s runner.Standing) float64 { return flag(s.Up && !s.Stopping) })},
		{Name: "icebath.service.ready", About: "Services of this icebath that do what they are for", Unit: "1", Kind: monitoring.Gauge,
			Labels: service, Read: m.each(func(s runner.Standing) float64 { return flag(s.Ready) })},
		{Name: "icebath.service.wanted", About: "Services of this icebath wanted up", Unit: "1", Kind: monitoring.Gauge, Labels: service,
			Read: m.each(func(s runner.Standing) float64 { return flag(s.Wanted) })},
		{Name: "icebath.service.held", About: "Services a person took down", Unit: "1", Kind: monitoring.Gauge, Labels: service,
			Read: m.each(func(s runner.Standing) float64 { return flag(s.Held) })},
		{Name: "icebath.service.gone", About: "Services down for good until a person brings them up", Unit: "1", Kind: monitoring.Gauge,
			Labels: service, Read: m.each(func(s runner.Standing) float64 { return flag(s.Gone != "") })},
		{Name: "icebath.service.unwell", About: "Services that are not well: wanted and not up and ready, or down for good", Unit: "1",
			Kind: monitoring.Gauge, Labels: service, Read: m.each(func(s runner.Standing) float64 { return flag(s.Unwell() != "") })},
		{Name: "icebath.service.starts", About: "Runs of each service started since this process started", Unit: "{start}",
			Kind: monitoring.Counter, Labels: service, Read: m.each(func(s runner.Standing) float64 { return float64(s.Starts) })},
		{Name: "icebath.service.deaths", About: "Runs of each service that died since this process started", Unit: "{death}",
			Kind: monitoring.Counter, Labels: service, Read: m.each(func(s runner.Standing) float64 { return float64(s.Deaths) })},
		{Name: "icebath.service.failing", About: "Runs of each service that died in a row before they lasted ten seconds", Unit: "{death}",
			Kind: monitoring.Gauge, Labels: service, Read: m.each(func(s runner.Standing) float64 { return float64(s.Failing) })},
		{Name: "icebath.runs.live", About: "Runs nobody types into going on in this icebath, by source and profile", Unit: "{run}",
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
		{Name: "icebath.runs.background", About: "Work going on in the background, such as the script of a job before its run", Unit: "{task}",
			Kind: monitoring.Gauge, Labels: []monitoring.Label{profile},
			Read: func(ctx context.Context) []monitoring.Point { return byProfile(m.load(ctx).Busy) }},
		{Name: "icebath.deliveries.waiting", About: "Places a result waits to be tried again at", Unit: "{delivery}", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{profile},
			Read:   func(ctx context.Context) []monitoring.Point { return byProfile(m.load(ctx).Retrying) }},
		{Name: "icebath.runs.ended", About: "Runs that ended, by source, how they ended and why", Unit: "{run}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{{Name: "source"}, {Name: "outcome", Values: outcomes}, {Name: monitoring.CauseLabel,
				Values: monitoring.Causes}}, From: runEnded},
		{Name: "icebath.runs.duration", About: "How long the runs that ended ran, by source and how they ended", Unit: "s",
			Kind: monitoring.Histogram, Labels: []monitoring.Label{{Name: "source"}, {Name: "outcome", Values: outcomes}}, From: runEnded,
			Value: "duration"},
		{Name: "icebath.deliveries.ended", About: "Places results were delivered to or given up on, by the kind of place", Unit: "{delivery}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "kind"}, {Name: "outcome", Values: settles}}, From: delivered},
		{Name: "icebath.runs.attempts", About: "Attempts of runs and tries of deliveries of the last day the ledgers keep, by kind and status",
			Unit: "{attempt}", Kind: monitoring.Gauge, Labels: []monitoring.Label{{Name: "kind", Values: []string{runner.KindRun,
				runner.KindDelivery}}, {Name: "status", Values: statuses}, profile}, Read: m.attempts},
	}
}

// Statuses an attempt stands in, as the ledger keeps them
var statuses = []string{runner.AttemptClaimed, runner.AttemptRunning, runner.AttemptCompleted, runner.AttemptFailed, runner.AttemptCancelled,
	runner.AttemptInterrupted, runner.AttemptUnknown, runner.AttemptMissed}

// The attempts of the last day of each profile whose schedules this icebath runs, as its ledger keeps them, by kind and status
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
		{Name: died, About: "A service died and starts again after a wait", Severity: monitoring.Error,
			Labels: append(service, monitoring.Label{Name: "kind", Values: ends}), Values: []string{"ran", "failing"}},
		{Name: started, About: "A service started again after it stopped or died", Severity: monitoring.Info, Labels: service},
		{Name: gone, About: "A service stays down until a person brings it up", Severity: monitoring.Error, Labels: service},
		{Name: unready, About: "A service is up and no longer does what it is for", Severity: monitoring.Warning, Labels: service},
		{Name: ready, About: "A service does what it is for again", Severity: monitoring.Info, Labels: service},
		{Name: held, About: "A person took a service down", Severity: monitoring.Warning, Labels: service},
		{Name: runEnded, About: "A run nobody typed into ended", Severity: monitoring.Info, Labels: run, Values: []string{"duration"}},
		{Name: runFailed, About: "A run nobody typed into failed", Severity: monitoring.Error, Labels: run, Values: []string{"duration"}},
		{Name: delivered, About: "A result was delivered to a place or given up on", Severity: monitoring.Info, Labels: delivery,
			Values: []string{"tries"}},
		{Name: undone, About: "A result could not be delivered to a place", Severity: monitoring.Warning, Labels: delivery,
			Values: []string{"tries"}},
	}
}

// Tells of each run as it ended: how it ended and why, and how long it ran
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

// Tells of each place a result was delivered to or given up on: the kind of place alone, never the rest of its address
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

// Looks at the services every two seconds and tells what changed since the last look: a death, a start after one, a service down for good,
// one no longer ready or ready again, one a person took down
func (m measures) Watch(ctx context.Context, tell func(monitoring.Event)) {
	last := map[string]runner.Standing{}
	// Services that were ready once in this process, so the first time one is ready is no event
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
