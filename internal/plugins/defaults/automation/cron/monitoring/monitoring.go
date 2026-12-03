package monitoring

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// How often the ends of the runs of jobs are looked at
const look = 2 * time.Second

// Kinds of event of the scheduled jobs
const (
	ended    = "icebath.cron.job.ended"
	failed   = "icebath.cron.job.failed"
	incident = "icebath.cron.incident"
)

// States and kinds of failure of an incident, as their labels name them
var (
	incidentStates = []string{"detected", "alerted", "resolved", "closed"}
	failureKinds   = []string{"rate_limit", "timeout", "auth", "delivery", "config", "script", "agent", "unknown"}
)

// How a run of a job ends, as the label names it
var statuses = []string{"ok", "error", "silent", "no_change", "stopped"}

type measures struct {
	config    *config.Config
	scheduler *server.Scheduler
	host      *runner.Runner
}

// What the scheduled jobs measure of themselves and tell of, as alpha's cron gauges did: the scheduler's heartbeat and its last tick that
// read every profile, runs late made up and skipped, the jobs on, running and overdue, whether their folder takes writes, and each run of
// a job as it ends
func Register(registry *monitoring.Registry, cfg *config.Config, scheduler *server.Scheduler, host *runner.Runner) {
	registry.Register(measures{config: cfg, scheduler: scheduler, host: host})
}

// What one profile's jobs say, as a collection reads it once
type profiled struct {
	enabled, running, overdue int
	writable                  bool
}

// The jobs of every profile whose schedules this icebath runs, by profile, read once for every measure of a collection
func (m measures) profiles(ctx context.Context) map[string]profiled {
	return monitoring.Shared(ctx, "cron.profiles", func() map[string]profiled {
		out := map[string]profiled{}
		for _, name := range m.host.Scheduled() {
			cfg := m.config.In(name)
			p := profiled{writable: m.scheduler.Writable(cfg) == nil}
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

// A measure of each profile, read from what its jobs say
func (m measures) each(read func(profiled) float64) func(ctx context.Context) []monitoring.Point {
	return func(ctx context.Context) []monitoring.Point {
		var out []monitoring.Point
		for name, p := range m.profiles(ctx) {
			out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: read(p)})
		}
		return out
	}
}

// past measures the seconds since the moment the pulse names. A zero moment or one still to come measures 0.
func past(read func(server.Pulse) time.Time, pulse func() server.Pulse) func(context.Context) []monitoring.Point {
	return func(context.Context) []monitoring.Point {
		at := read(pulse())
		if at.IsZero() {
			return []monitoring.Point{{Value: 0}}
		}
		return []monitoring.Point{{Value: max(time.Since(at).Seconds(), 0)}}
	}
}

// A total of each profile, read from a count of the pulse by profile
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
		{Name: "icebath.cron.scheduler.overdue", About: "How late the scheduler's planned look is, 0 while it is on time or waits for a change",
			Unit: "s", Kind: monitoring.Gauge, Read: past(func(p server.Pulse) time.Time { return p.Next }, pulse)},
		{Name: "icebath.cron.scheduler.failing_for", About: "How long the scheduler has failed to read the jobs, 0 while it reads them",
			Unit: "s", Kind: monitoring.Gauge, Read: past(func(p server.Pulse) time.Time {
				if p.Fault == "" {
					return time.Time{}
				}
				return p.FaultAt
			}, pulse)},
		{Name: "icebath.cron.scheduler.catch_up", About: "Runs of jobs that came late and were made up", Unit: "{run}",
			Kind: monitoring.Counter, Labels: labels, Read: counted(func(p server.Pulse) map[string]int { return p.Caught }, pulse)},
		{Name: "icebath.cron.runs.skipped", About: "Runs of jobs skipped: too late with missed runs not made up, or jobs that could not be read",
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
		{Name: "icebath.cron.jobs.enabled", About: "Jobs on that run on their own", Unit: "{job}", Kind: monitoring.Gauge, Labels: labels,
			Read: m.each(func(p profiled) float64 { return float64(p.enabled) })},
		{Name: "icebath.cron.jobs.running", About: "Jobs with a run going on", Unit: "{job}", Kind: monitoring.Gauge, Labels: labels,
			Read: m.each(func(p profiled) float64 { return float64(p.running) })},
		{Name: "icebath.cron.jobs.overdue", About: "Jobs past their time by more than they may be late", Unit: "{job}", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(p profiled) float64 { return float64(p.overdue) })},
		{Name: "icebath.cron.store.writable", About: "Whether the folder of each profile's jobs takes writes", Unit: "1", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(p profiled) float64 { return flag(p.writable) })},
		{Name: "icebath.cron.jobs.ended", About: "Runs of jobs that ended, by how they ended", Unit: "{run}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{profile, {Name: "status", Values: statuses}}, From: ended},
		{Name: "icebath.cron.jobs.duration", About: "How long the runs of jobs took", Unit: "s", Kind: monitoring.Histogram,
			Labels: []monitoring.Label{{Name: "status", Values: statuses}}, From: ended, Value: "duration"},
		{Name: "icebath.cron.incidents.open", About: "Open incidents of jobs that keep failing, by the kind of failure", Unit: "{incident}",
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
		{Name: "icebath.cron.incidents.changed", About: "Incidents of jobs that opened, were told, resolved or were acknowledged",
			Unit: "{incident}", Kind: monitoring.Counter, Labels: []monitoring.Label{profile, {Name: "state", Values: incidentStates}},
			From: incident},
		{Name: "icebath.cron.holds.active", About: "Providers whose limit holds jobs back until it lifts", Unit: "{provider}",
			Kind: monitoring.Gauge, Labels: labels, Read: func(context.Context) []monitoring.Point {
				var out []monitoring.Point
				for _, name := range m.host.Scheduled() {
					if n := len(m.scheduler.Holds(m.config.In(name)).Active(time.Now())); n > 0 {
						out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(n)})
					}
				}
				return out
			}},
		{Name: "icebath.cron.retries.pending", About: "Jobs waiting to run again after their model could not be reached", Unit: "{job}",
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
		{Name: ended, About: "A run of a scheduled job ended", Severity: monitoring.Info, Labels: labels, Values: []string{"duration"}},
		{Name: failed, About: "A run of a scheduled job failed", Severity: monitoring.Error, Labels: labels, Values: []string{"duration"}},
		{Name: incident, About: "An incident of a job that keeps failing opened, was told, resolved or was acknowledged",
			Severity: monitoring.Warning, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "job", Opaque: true},
				{Name: "state", Values: incidentStates}, {Name: "kind", Values: failureKinds}}},
	}
}

// Looks at the ends of the runs of jobs and the changes of their incidents every two seconds and tells each since the last look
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
