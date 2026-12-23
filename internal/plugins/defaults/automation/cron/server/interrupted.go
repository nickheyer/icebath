package server

import (
	"context"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/incidents"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Ended books a job run that the runner cut off because the icebath process running it exited, so the job shows the failure, its
// incident opens and its failure targets are told, as they would be for a run that failed while icebath watched it. The run is never
// repeated from here: whether it did its work is unknown.
func (s *Scheduler) Ended(record runner.Record) {
	if record.Source != Source || record.State != runner.Interrupted || record.Origin == "" || record.Profile == "" {
		return
	}
	cfg := s.config.In(record.Profile)
	s.host.Go(record.Profile, func(ctx context.Context) { s.interrupted(ctx, cfg, record) })
}

// Delivered ignores delivery settlements, since job deliveries report through their own callbacks.
func (s *Scheduler) Delivered(string, runner.Sending) {}

// interrupted books the cut-off run on its job, fenced so it never overwrites a run booked after it began and never counts twice
// toward the job's repeat limit when a catch-up run of the same job is already running.
func (s *Scheduler) interrupted(ctx context.Context, cfg *config.Config, ended runner.Record) {
	store := storeOf(cfg)
	jobs, err := store.Load()
	if err != nil {
		log.Warn().Str("profile", cfg.Profile()).Str("job", ended.Origin).Err(err).Msg("Failed to read jobs to book an interrupted run")
		return
	}
	job, err := Find(jobs, ended.Origin)
	if err != nil || !job.LastRunAt.Before(ended.Started) {
		// The job was removed, which also ends its runs, or a later run is already booked on it.
		return
	}
	status, failure := statusError, interruptedFailure(ended.Reply.Failure)
	if ended.Reply.Halt == runner.HaltAsked {
		status = statusStopped
	}
	output, err := store.keep(job, ended.Started, record(job, ended.Started, status, "", failure), cfg.GetInt(cronconfig.Outputs))
	if err != nil {
		log.Warn().Str("job", job.ID).Err(err).Msg("Failed to save the interrupted run output")
	}
	notice := true
	var incident *incidents.Incident
	if status == statusError {
		incident, notice = s.failedRun(ctx, cfg, job, failure, output)
	}
	// A catch-up run already started for this job serves the same occurrence and books its own completion.
	again := s.Running(cfg, job.ID)
	// A run asked for by hand served no scheduled occurrence (extra.go), so it neither spends a run of the repeat budget nor completes a
	// one-time job.
	extra := ended.Asked != nil && ended.Asked.Occurrence.IsZero()
	booked := false
	_, err = store.Update(context.WithoutCancel(ctx), job.ID, func(stored *Job) error {
		if !stored.LastRunAt.Before(ended.Started) {
			return nil
		}
		booked = true
		stored.LastRunAt, stored.LastStatus, stored.LastError = ended.Started, status, keptError(cfg, failure)
		stored.LastDeliveryError = ""
		switch status {
		case statusError:
			stored.FailureStreak++
		case statusStopped:
			// A stop someone asked for is not a failure, as for a run booked while icebath watched it.
			stored.LastError = ""
		}
		if !again && !extra && status != statusStopped {
			stored.Repeat.Completed++
		}
		// A stopped one-time run ends its job as a stopped run booked while icebath watched it does, instead of leaving it scheduled
		// with no next run.
		if !again && !extra && ((stored.Repeat.Times != nil && stored.Repeat.Completed >= *stored.Repeat.Times) ||
			stored.Schedule.Kind == KindOnce) {
			stored.State, stored.NextRunAt = Completed, time.Time{}
		}
		if status == statusError && notice {
			stored.LastAlertAt = time.Now()
		}
		return nil
	})
	if err != nil {
		if unwritable(err) {
			s.failedWrite(cfg, err, "an interrupted run was not booked on its job", "finish", nil)
		}
		log.Warn().Str("profile", cfg.Profile()).Str("job", job.ID).Err(err).Msg("Failed to book an interrupted run on its job")
		return
	}
	s.savedWrite(cfg)
	if !booked {
		return
	}
	s.changed(cfg)
	s.pulse.ended(JobEnd{Profile: cfg.Profile(), Job: job.ID, Status: status, Failure: failure, Started: ended.Started, Ended: ended.Ended})
	if status == statusError {
		s.deliver(cfg, nil, job, outcome{status: status, failure: failure, session: ended.Session}, incident, notice, nil)
	}
	log.Info().Str("profile", cfg.Profile()).Str("job", job.ID).Str("run", ended.ID).Msg("Booked interrupted run on its job")
}

// interruptedFailure states that a cut-off run's outcome is unknown, keeping the runner's reason for how the run ended.
func interruptedFailure(why string) string {
	why = strs.Filled(strs.Full(strings.TrimSpace(why)), "The icebath process running this job exited before the run finished.")
	return why + " Whether it finished its work is unknown, so it was not repeated automatically. The job runs again at its next " +
		"scheduled time."
}
