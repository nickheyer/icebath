package server

import (
	"cmp"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/crontab"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a schedule means and when it runs next, as the Jobs screen, /cron and the cronjob tool show it
type Explained struct {
	// What it means in plain English, a whole sentence
	Meaning string
	// Its next fires, in the zone it is read in
	Next []time.Time
	// What to know of the fires shown, such as that H takes its value from the job's id once the job is made. Empty for nothing
	Note string
}

// What the schedule means in plain English and its next fires read in the zone, as many as asked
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
			out.Note = "H takes its value from the job's id once the job is made, so the times here are an example."
		case random:
			out.Note = "R draws again for each run, so the times here are one draw."
		}
	case KindInterval:
		out.Meaning = "Every " + strs.Span(s.Every) + ", counted from each run."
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

// What the job's schedule means and its next three fires, read in the job's zone, otherwise the profile's
func ExplainJob(cfg *config.Config, job *Job) Explained {
	return Explain(job.Schedule, jobZone(job, zone(cfg)), 3)
}
