package status

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	scheduler *server.Scheduler
}

func Register(registry *status.Registry, scheduler *server.Scheduler) {
	registry.Register(report{scheduler: scheduler})
}

// Sections reports the profile's scheduled jobs: at every depth, how many are on and how many failed last time. The full report adds each
// job's schedule, next run and last result
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	jobs, err := r.scheduler.List(cfg)
	if err != nil {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{{Label: "Scheduled jobs", Value: "Can't be read", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	on, failing := 0, 0
	for _, job := range jobs {
		if job.Enabled {
			on++
		}
		if job.LastError != "" {
			failing++
		}
	}
	row := status.Row{Label: "Scheduled jobs", Value: strs.Count(len(jobs), "job") + ", " + strs.Number(float64(on)) + " on", Mark: status.Good}
	switch {
	case len(jobs) == 0:
		row.Value, row.Mark = "", status.Off
	case failing > 0:
		row.Value += ", " + strs.Agreeing(failing, "job", "failed", "failed") + " last time"
		row.Mark = status.Warn
	}
	book := r.scheduler.Incidents(cfg)
	if open := book.Of("", true); len(open) > 0 {
		row.Value += ", " + strs.Agreeing(len(open), "incident", "is", "are") + " open"
		row.Mark = status.Warn
	}
	// Providers whose limit holds jobs back until it lifts
	holds := r.scheduler.Holds(cfg).Active(time.Now())
	if len(holds) > 0 {
		row.Value += ", " + strs.Agreeing(len(holds), "provider", "is", "are") + " delaying jobs"
		row.Mark = status.Warn
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
	}
	for _, job := range jobs {
		item := status.Row{Label: job.Name, Value: job.Schedule.Display, Mark: status.Good}
		for _, i := range book.Of(job.ID, true) {
			item.Mark = status.Warn
			item.Rows = append(item.Rows, status.Row{Label: "Incident " + i.ID, Mark: status.Warn, Value: i.State + ", " +
				strings.ReplaceAll(i.Kind, "_", " ") + ", " + strs.Count(i.Failures, "failure") + " since " + i.First.Local().Format(time.DateTime),
				Notes: []string{strs.Full(strs.Line(i.Error))}})
		}
		if h := r.scheduler.Holding(cfg, job); h != nil {
			item.Mark = status.Warn
			item.Rows = append(item.Rows, status.Row{Label: "Held", Value: "until " + h.Until.Local().Format(time.DateTime), Mark: status.Warn,
				Notes: []string{h.Said()}})
		}
		if job.Retry != nil {
			item.Mark = status.Warn
			item.Rows = append(item.Rows, status.Row{Label: "Retry", Value: job.Retry.At.Local().Format(time.DateTime), Mark: status.Warn,
				Notes: []string{job.Retry.Said()}})
		}
		switch {
		case !job.Enabled:
			item.Value, item.Mark = item.Value+", paused", status.Off
			if !job.ResumeAt.IsZero() {
				item.Value += " until " + job.ResumeAt.Local().Format(time.DateTime)
			}
			if job.PausedReason != "" {
				item.Notes = append(item.Notes, strs.Full(job.PausedReason))
			}
		case r.scheduler.Running(cfg, job.ID):
			item.Value += ", running now"
		case !job.NextRunAt.IsZero():
			item.Value += ", next " + job.NextRunAt.Local().Format(time.DateTime)
		}
		if !job.LastRunAt.IsZero() {
			last := status.Row{Label: "Last run", Value: job.LastRunAt.Local().Format(time.DateTime) + ", " + strs.Filled(job.LastStatus, "done")}
			if job.LastError != "" {
				item.Mark, last.Mark = status.Bad, status.Bad
				last.Notes = []string{strs.Full(job.LastError)}
			}
			if job.LastDeliveryError != "" {
				last.Mark = status.Warn
				last.Notes = append(last.Notes, "Not delivered: "+strs.Full(job.LastDeliveryError))
			}
			item.Rows = append(item.Rows, last)
		}
		if job.Deliver != "" {
			item.Rows = append(item.Rows, status.Row{Label: "Delivers to", Value: job.Deliver})
		}
		// Pinned while it names its own model, which it runs on whatever the main model becomes, with no fallback
		if pausing.Pinned(job.Provider, job.Model) {
			pinned := strs.Filled(job.Model, job.Provider)
			if job.Model != "" && job.Provider != "" {
				pinned = job.Model + " on " + job.Provider
			}
			pin := status.Row{Label: "Pinned to", Value: pinned, Notes: []string{"It never falls back to other models."}}
			if !r.scheduler.PinnedHere(cfg, job) {
				pin.Mark = status.Bad
				pin.Notes = append(pin.Notes, "The profile no longer has "+job.Provider+", so its runs fail.")
			}
			item.Rows = append(item.Rows, pin)
		}
		row.Rows = append(row.Rows, item)
	}
	rows := []status.Row{row, r.faulted(r.clock(cfg))}
	for _, h := range holds {
		rows = append(rows, status.Row{Label: "Held by " + h.Provider, Value: "until " + h.Until.Local().Format(time.DateTime), Mark: status.Warn,
			Notes: []string{"Its " + strings.ReplaceAll(cmp.Or(h.Kind, "limit"), "_", " ") + " since " + h.Since.Local().Format(time.DateTime) +
				". /cron lift " + h.Provider + " lifts it."}})
	}
	return []status.Section{{Name: status.Automation, Rows: rows}}
}

// What decides when the jobs of the profile run: this icebath's own clock, or an outside scheduler with the fires it claimed and the runs it
// let pass unfired, or why the scheduler the setting names does not decide
func (r report) clock(cfg *config.Config) status.Row {
	clock, why := r.scheduler.Clock(cfg)
	row := status.Row{Label: "Scheduler", Value: clock.Title}
	if why != "" {
		row.Value, row.Mark = "Built in, in the place of "+cfg.GetString(cronconfig.Scheduler), status.Warn
		row.Notes = []string{why}
		return row
	}
	if clock.Inside {
		return row
	}
	row.Mark = status.Good
	if driving := r.scheduler.Driving(cfg.Profile()); driving.Clock == clock.Name {
		row.Value += ", " + strs.Count(driving.Fired, "fire") + " since " + driving.Since.Local().Format(time.DateTime)
	}
	if missed := r.scheduler.Pulse().Unfired[cfg.Profile()]; missed > 0 {
		row.Mark = status.Warn
		row.Notes = append(row.Notes, "It let "+strs.Count(missed, "run")+" pass the grace unfired, which this icebath fired late.")
	}
	return row
}

// The row of the scheduler with the last look for jobs that could not read them, until a look reads every profile's
func (r report) faulted(row status.Row) status.Row {
	p := r.scheduler.Pulse()
	if p.Fault == "" {
		return row
	}
	row.Mark = status.Warn
	row.Notes = append(row.Notes, "The look for jobs due at "+p.FaultAt.Local().Format(time.DateTime)+" failed: "+strs.Lower(strs.Full(p.Fault)))
	return row
}
