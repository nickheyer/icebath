package server

import (
	"cmp"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/crontab"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Explained summarizes a schedule in plain English along with upcoming run times.
type Explained struct {
	// Meaning is a plain-English description of the schedule.
	Meaning string
	// Next lists upcoming run times in the target timezone.
	Next []time.Time
	// Note provides extra context about the previewed times, or is empty.
	Note string
}

// Explain describes s in plain English and computes up to count upcoming run times in zone.
func Explain(s Schedule, zone *time.Location, count int) Explained {
	var out Explained
	switch s.Kind {
	case KindCron:
		e, err := crontab.Parse(s.Expr, cmp.Or(s.Hash, unmade))
		if err != nil {
			out.Meaning = strs.Full(err.Error())
			return out
		}
		out.Meaning = e.Describe()
		hashed, random := e.Picks()
		switch {
		case hashed && s.Hash == "":
			out.Note = "H uses a hash of the job ID once created, so these times are an example."
		case random:
			out.Note = "R picks a random value on each run, so these times are one sample."
		}
	case KindInterval:
		out.Meaning = "Every " + strs.Span(s.Every) + ", measured from each run."
	case KindOnce:
		out.Meaning = "Once, at " + s.RunAt.In(zone).Format("Mon 2 Jan 2006 15:04") + "."
	}
	last, now := time.Time{}, time.Now()
	for i := range count {
		next, err := NextRun(s, last, now, zone, i)
		if err != nil || next.IsZero() {
			break
		}
		out.Next = append(out.Next, next.In(zone))
		last, now = next, next
		if !s.Recurring() {
			break
		}
	}
	return out
}

// ExplainJob describes job's schedule and its next three run times in the job or profile timezone.
func ExplainJob(cfg *config.Config, job *Job) Explained {
	return Explain(job.Schedule, jobZone(job, zone(cfg)), 3)
}
