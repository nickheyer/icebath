package monitoring

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// Poll interval for forwarding job run completions and incident state changes to metrics.
const look = 2 * time.Second

// Cron monitoring event names.
const (
	ended    = "icebath.cron.job.ended"
	failed   = "icebath.cron.job.failed"
	incident = "icebath.cron.incident"
)

// Metric label values for incident states and failure kinds.
var (
	incidentStates = []string{"detected", "alerted", "resolved", "closed"}
	failureKinds   = []string{"rate_limit", "timeout", "auth", "delivery", "config", "script", "agent", "unknown"}
)

// Metric label values for job run outcomes.
var statuses = []string{"ok", "error", "silent", "no_change", "stopped"}

type measures struct {
	config    *config.Config
	scheduler *server.Scheduler
	host      *runner.Runner
}

// Register adds scheduled job gauges, counters, histograms, and event watchers.
func Register(registry *monitoring.Registry, cfg *config.Config, scheduler *server.Scheduler, host *runner.Runner) {
	registry.Register(measures{config: cfg, scheduler: scheduler, host: host})
}

// profiled stores aggregated job counts and store writability for a single profile.
type profiled struct {
	enabled, running, overdue int
	writable                  bool
}

// profiles collects job counts across all scheduled profiles once per scrape.
func (m measures) profiles(ctx context.Context) map[string]profiled {
	return monitoring.Shared(ctx, "cron.profiles", func() map[string]profiled {
		out := map[string]profiled{}
		for _, name := range m.host.Scheduled() {
			cfg := m.config.In(name)
			// A store whose saves fail in this process stays unwritable until a save lands, even when a scratch file can be created.
			p := profiled{writable: m.scheduler.Degraded(cfg) == nil && m.scheduler.Writable(cfg) == nil}
			jobs, err := m.scheduler.List(cfg)
			if err != nil {
				out[name] = p
				continue
			}
			for _, job := range jobs {
				if job.Runnable() {
					p.enabled++
				}
				if m.scheduler.Running(cfg, job.ID) {
					p.running++
				}
				if m.scheduler.Overdue(cfg, job) {
					p.overdue++
				}
			}
			out[name] = p
		}
		return out
	})
}

// each builds a metric reader from a per-profile summary field.
func (m measures) each(read func(profiled) float64) func(ctx context.Context) []monitoring.Point {
	return func(ctx context.Context) []monitoring.Point {
		var out []monitoring.Point
		for name, p := range m.profiles(ctx) {
			out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: read(p)})
		}
		return out
	}
}

// past measures seconds elapsed since the timestamp returned by read, or 0 if zero or in the future.
func past(read func(server.Pulse) time.Time, pulse func() server.Pulse) func(context.Context) []monitoring.Point {
	return func(context.Context) []monitoring.Point {
		at := read(pulse())
		if at.IsZero() {
			return []monitoring.Point{{Value: 0}}
		}
		return []monitoring.Point{{Value: max(time.Since(at).Seconds(), 0)}}
	}
}

// counted builds a metric reader from a per-profile pulse counter map.
func counted(read func(server.Pulse) map[string]int, pulse func() server.Pulse) func(context.Context) []monitoring.Point {
	return func(context.Context) []monitoring.Point {
		var out []monitoring.Point
		for name, count := range read(pulse()) {
			out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(count)})
		}
		return out
	}
}

func (m measures) Metrics() []monitoring.Metric {
	profile := monitoring.Label{Name: "profile", Opaque: true}
	labels := []monitoring.Label{profile}
	flag := func(on bool) float64 {
		if on {
			return 1
		}
		return 0
	}
	pulse := m.scheduler.Pulse
	return []monitoring.Metric{
		{Name: "icebath.cron.scheduler.overdue", About: "Seconds past planned scheduler check (0 if on time or idle)",
			Unit: "s", Kind: monitoring.Gauge, Read: past(func(p server.Pulse) time.Time { return p.Next }, pulse)},
		{Name: "icebath.cron.scheduler.failing_for", About: "Seconds since the scheduler began failing to read jobs (0 if healthy)",
			Unit: "s", Kind: monitoring.Gauge, Read: past(func(p server.Pulse) time.Time {
				if p.Fault == "" {
					return time.Time{}
				}
				return p.FaultAt
			}, pulse)},
		{Name: "icebath.cron.scheduler.catch_up", About: "Late job runs that were caught up", Unit: "{run}",
			Kind: monitoring.Counter, Labels: labels, Read: counted(func(p server.Pulse) map[string]int { return p.Caught }, pulse)},
		{Name: "icebath.cron.runs.skipped", About: "Skipped job runs: too late without catch-up, or unreadable jobs",
			Unit: "{run}", Kind: monitoring.Counter, Labels: []monitoring.Label{profile, {Name: "why", Values: []string{"late", "unread"}}},
			Read: func(context.Context) []monitoring.Point {
				p := pulse()
				var out []monitoring.Point
				for name, count := range p.Late {
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": name, "why": "late"}, Value: float64(count)})
				}
				for name, count := range p.Unread {
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": name, "why": "unread"}, Value: float64(count)})
				}
				return out
			}},
		{Name: "icebath.cron.jobs.enabled", About: "Enabled scheduled jobs", Unit: "{job}", Kind: monitoring.Gauge, Labels: labels,
			Read: m.each(func(p profiled) float64 { return float64(p.enabled) })},
		{Name: "icebath.cron.jobs.running", About: "Jobs with an active run", Unit: "{job}", Kind: monitoring.Gauge, Labels: labels,
			Read: m.each(func(p profiled) float64 { return float64(p.running) })},
		{Name: "icebath.cron.jobs.overdue", About: "Jobs overdue past their grace window", Unit: "{job}", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(p profiled) float64 { return float64(p.overdue) })},
		{Name: "icebath.cron.store.writable", About: "Whether each profile's jobs folder is writable", Unit: "1", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(p profiled) float64 { return flag(p.writable) })},
		{Name: "icebath.cron.jobs.ended", About: "Finished job runs, by outcome", Unit: "{run}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{profile, {Name: "status", Values: statuses}}, From: ended},
		{Name: "icebath.cron.jobs.duration", About: "Job run duration", Unit: "s", Kind: monitoring.Histogram,
			Labels: []monitoring.Label{{Name: "status", Values: statuses}}, From: ended, Value: "duration"},
		{Name: "icebath.cron.incidents.open", About: "Open incidents for repeatedly failing jobs, by failure kind", Unit: "{incident}",
			Kind: monitoring.Gauge, Labels: []monitoring.Label{profile, {Name: "kind", Values: failureKinds}},
			Read: func(context.Context) []monitoring.Point {
				var out []monitoring.Point
				for _, name := range m.host.Scheduled() {
					counts := map[string]int{}
					for _, i := range m.scheduler.Incidents(m.config.In(name)).Of("", true) {
						counts[i.Kind]++
					}
					for kind, n := range counts {
						out = append(out, monitoring.Point{Labels: map[string]string{"profile": name, "kind": kind}, Value: float64(n)})
					}
				}
				return out
			}},
		{Name: "icebath.cron.incidents.changed", About: "Job incidents opened, reported, resolved or acknowledged",
			Unit: "{incident}", Kind: monitoring.Counter, Labels: []monitoring.Label{profile, {Name: "state", Values: incidentStates}},
			From: incident},
		{Name: "icebath.cron.delays.active", About: "Providers with a limit that is delaying jobs", Unit: "{provider}",
			Kind: monitoring.Gauge, Labels: labels, Read: func(context.Context) []monitoring.Point {
				var out []monitoring.Point
				for _, name := range m.host.Scheduled() {
					if n := len(m.scheduler.Holds(m.config.In(name)).Active(time.Now())); n > 0 {
						out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(n)})
					}
				}
				return out
			}},
		{Name: "icebath.cron.retries.pending", About: "Jobs queued for retry after an unreachable model error", Unit: "{job}",
			Kind: monitoring.Gauge, Labels: labels, Read: func(context.Context) []monitoring.Point {
				var out []monitoring.Point
				for _, name := range m.host.Scheduled() {
					jobs, err := m.scheduler.List(m.config.In(name))
					if err != nil {
						continue
					}
					n := 0
					for _, job := range jobs {
						if job.Retry != nil {
							n++
						}
					}
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(n)})
				}
				return out
			}},
	}
}

func (measures) Happenings() []monitoring.Happening {
	labels := []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "job", Opaque: true}, {Name: "status", Values: statuses}}
	return []monitoring.Happening{
		{Name: ended, About: "A scheduled job run finished", Severity: monitoring.Info, Labels: labels, Values: []string{"duration"}},
		{Name: failed, About: "A scheduled job run failed", Severity: monitoring.Error, Labels: labels, Values: []string{"duration"}},
		{Name: incident, About: "An incident for a repeatedly failing job was opened, reported, resolved or acknowledged",
			Severity: monitoring.Warning, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "job", Opaque: true},
				{Name: "state", Values: incidentStates}, {Name: "kind", Values: failureKinds}}},
	}
}

// Watch polls scheduler run completions and incident transitions every 2 seconds and emits monitoring events.
func (m measures) Watch(ctx context.Context, tell func(monitoring.Event)) {
	seen, changed := 0, 0
	for _, end := range m.scheduler.Pulse().Ends {
		seen = end.Seq
	}
	for _, change := range m.scheduler.Changes() {
		changed = change.Seq
	}
	for {
		for _, change := range m.scheduler.Changes() {
			if change.Seq <= changed {
				continue
			}
			changed = change.Seq
			tell(monitoring.Event{Name: incident, Labels: map[string]string{"profile": change.Profile, "job": change.Job, "state": change.State,
				"kind": change.Kind}, At: change.At})
		}
		for _, end := range m.scheduler.Pulse().Ends {
			if end.Seq <= seen {
				continue
			}
			seen = end.Seq
			event := monitoring.Event{Name: ended, Labels: map[string]string{"profile": end.Profile, "job": end.Job, "status": end.Status},
				Values: map[string]float64{"duration": end.Ended.Sub(end.Started).Seconds()}, At: end.Ended}
			if end.Status == "error" {
				event.Cause = monitoring.Classify(end.Failure)
			}
			tell(event)
			if end.Status == "error" {
				event.Name = failed
				tell(event)
			}
		}
		timer := time.NewTimer(look)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
