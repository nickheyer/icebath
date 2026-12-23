package server

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// stopWhy is the reason a stopped job run reports when the request gives none.
const stopWhy = "The run was stopped on request."

// Stopped reports what a stop request found for a job.
type Stopped struct {
	Job *Job
	// Runs lists the job's runs asked to stop, as they were when asked. It is empty when no run was in flight, which is not an error.
	Runs []runner.Record
	// Dequeued reports that a run-now queued on the job was dropped before it started.
	Dequeued bool
	// Dropped counts the deliveries of the job's latest run that still waited for a try and were dropped.
	Dropped int
}

// Message returns a one-sentence summary of the stop for the person who asked.
func (s Stopped) Message() string {
	var out []string
	switch {
	case len(s.Runs) == 0 && !s.Dequeued && s.Dropped == 0:
		return "No run of " + s.Job.Title() + " is in flight, so there was nothing to stop."
	case len(s.Runs) == 0:
		out = append(out, "No run of "+s.Job.Title()+" is in flight.")
	case len(s.Runs) == 1 && s.Runs[0].State == runner.Left:
		out = append(out, fmt.Sprintf("Stop requested for run %s of %s. The icebath process that ran it exited, so it is booked as stopped "+
			"instead of resuming.", s.Runs[0].ID, s.Job.Title()))
	case len(s.Runs) == 1 && s.Runs[0].PID != 0 && s.Runs[0].PID != os.Getpid():
		out = append(out, fmt.Sprintf("Stop requested for run %s of %s. The icebath process running it (process %d) stops it at its next "+
			"check, within a few seconds.", s.Runs[0].ID, s.Job.Title(), s.Runs[0].PID))
	case len(s.Runs) == 1:
		out = append(out, fmt.Sprintf("Stopping run %s of %s.", s.Runs[0].ID, s.Job.Title()))
	default:
		ids := make([]string, len(s.Runs))
		for i, run := range s.Runs {
			ids[i] = run.ID
		}
		out = append(out, fmt.Sprintf("Stopping %s of %s: %s.", strs.Count(len(s.Runs), "run"), s.Job.Title(), strings.Join(ids, ", ")))
	}
	if s.Dequeued {
		out = append(out, "The run-now queued on it was dropped and will not start.")
	}
	if s.Dropped > 0 {
		out = append(out, "Its last run's "+strs.Count(s.Dropped, "delivery")+" that had not gone out yet will not be sent.")
	}
	return strings.Join(out, " ")
}

// Stop stops the job ref wherever it is in flight, giving why as the reason its history and failure notice show: a run-now queued on the
// job is dropped before it can start, every run of the job is stopped in any icebath process whether it waits for a slot or runs, and
// the deliveries its latest run still has waiting are dropped. A run stopped this way books a stopped run, never a failure: it opens no
// incident and does not count toward the failure streak. A second request for a run already asked to stop keeps the first reason, which
// the run may already have reported.
func (s *Scheduler) Stop(cfg *config.Config, ref, why string) (Stopped, error) {
	store := storeOf(cfg)
	jobs, err := store.Load()
	if err != nil {
		return Stopped{}, err
	}
	job, err := Find(jobs, ref)
	if err != nil {
		return Stopped{}, err
	}
	why = strs.Filled(strs.Full(strings.TrimSpace(why)), stopWhy)
	stopped := Stopped{Job: job}
	// The queue goes first, because a stopped run releases the job and a queued run-now would start in its place.
	var told []string
	if !job.Queued.IsZero() {
		if _, err := store.Update(context.Background(), job.ID, func(stored *Job) error {
			if stored.Queued.IsZero() {
				return nil
			}
			told, stopped.Dequeued = stored.QueuedReport, true
			stored.Queued, stored.ManualRunPrompt, stored.QueuedReport, stored.QueuedKeys = time.Time{}, "", nil, nil
			stored.QueuedAuthor, stored.QueuedPlace, stored.QueuedAsked = nil, "", ""
			return nil
		}); err != nil {
			log.Warn().Str("profile", cfg.Profile()).Str("job", job.ID).Err(err).Msg("Failed to drop the run-now queued on a stopped job")
		}
	}
	stopped.Runs = s.host.StopOf(cfg.Profile(), Source, job.ID, why)
	stopped.Dropped = s.host.DropOf(cfg, Source, job.ID, why)
	if stopped.Dequeued {
		s.changed(cfg)
		text := redact.Egress(cfg.Profile(), fmt.Sprintf("The run-now of job %q (%s) that waited for its current run will not start, "+
			"because the job was stopped: %s", job.Title(), job.ID, why), false, false)
		for _, session := range told {
			if err := s.host.Note(context.Background(), session, text); err != nil {
				log.Debug().Str("profile", cfg.Profile()).Str("job", job.ID).Err(err).Msg("Failed to tell a chat that its queued run-now was dropped")
			}
		}
	}
	return stopped, nil
}
