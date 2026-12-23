package server

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// A run that could not start for a reason outside the job, such as icebath stopping as it came due or a process without sessions,
// is held instead of failed: no run is booked, the scheduled instant does not move, and the job records why so listings can show it.
// A slot lost to a restart window is a missed fire, not a job failure.

// sessionless is the reason agent jobs are held in a process that has no sessions to run them in.
const sessionless = "Sessions are unavailable in this icebath, so agent jobs cannot run here. They run once an icebath with sessions " +
	"schedules this profile."

// Reasons a dispatched run did not start, recorded on its job while its scheduled instant waits for the next check.
const (
	stopping = "icebath was stopping when this run came due, so it did not start. It runs when icebath starts again, following its " +
		"catch-up and grace settings."
	pausedFirst = "Scheduled jobs were paused while this run waited for its turn, so it did not start. It runs once they resume, " +
		"following its catch-up and grace settings."
	strandedRun = "The icebath process that started this run stopped before the run began, so it did not start. It runs at the next " +
		"check, following its catch-up and grace settings."
)

// notStarted returns why the runner did not start a run, or empty when the run started: icebath was stopping before the run opened, or
// the run was stopped by shutdown or a pause while it waited for its turn, before it prepared or sent anything.
func notStarted(ran *runner.Run, err error) string {
	switch {
	case errors.Is(err, runner.ErrStopping):
		return stopping
	case err != nil || ran == nil || !ran.Reply.Unstarted:
		return ""
	case ran.Reply.Halt == runner.HaltShutdown:
		return stopping
	case ran.Reply.Halt == runner.HaltPaused:
		return pausedFirst
	}
	return ""
}

// strand is a dispatched occurrence that no run of its job will book: the instant it fired, and whether a run did open for it.
type strand struct {
	fired time.Time
	ran   bool
}

// lostBooking is the error kept on a job whose run ended but whose result could not be saved on the job.
const lostBooking = "The run for this occurrence ended, but its result could not be saved on the job. Its outcome is in the run history."

// stranded returns the jobs whose dispatched occurrence will not be booked by a run: no run lock is held and no run of the job is live
// in any process, yet the job still shows the instant as fired and not booked. When no run opened for it (no ledger attempt and no ended
// record since the instant), the process that advanced the instant stopped, or the run gave up, before the run opened, so nothing the
// run would do can have happened and the instant goes back to the job. When a run did open and end, only its booking on the job was lost,
// so the occurrence is settled as served and never run again. Jobs fired by an external clock keep their claim until it is released and
// are left to that flow.
func (s *Scheduler) stranded(cfg *config.Config, store *Store, jobs []*Job) map[string]strand {
	var out map[string]strand
	for _, job := range jobs {
		if job.Fired.IsZero() || !job.Fired.After(job.LastRunAt) || job.Claim != nil || job.State == Completed || store.busy(job.ID) {
			continue
		}
		opened, live := s.host.Opened(cfg, Source, job.ID, job.Fired)
		if live {
			continue
		}
		if out == nil {
			out = map[string]strand{}
		}
		out[job.ID] = strand{fired: job.Fired, ran: opened}
	}
	return out
}

// restore settles a stranded job inside a store change, when the job still shows the same dispatch and no run of it took the lock since
// the check: an occurrence no run opened for goes back to the job, and one whose booking was lost is marked served, ending a one-time
// job. It reports whether the instant went back.
func restore(cfg *config.Config, store *Store, job *Job, found strand, now time.Time) bool {
	if found.fired.IsZero() || !job.Fired.Equal(found.fired) || !job.Fired.After(job.LastRunAt) || job.State == Completed ||
		store.busy(job.ID) {
		return false
	}
	if found.ran {
		job.LastRunAt, job.LastError = found.fired, keptError(cfg, lostBooking)
		if job.Schedule.Kind == KindOnce && job.NextRunAt.IsZero() {
			job.State = Completed
		}
		return false
	}
	job.NextRunAt, job.Fired = found.fired, time.Time{}
	job.LastFireError, job.LastFireErrorAt = strandedRun, now
	return true
}

// dispatchable reports whether this process can run job: agentless jobs always can, agent jobs need sessions.
func (s *Scheduler) dispatchable(job *Job) bool {
	if job.NoAgent {
		return true
	}
	_, ok := s.host.Driver()
	return ok
}

// unstarted records that the run of job id serving the scheduled instant at did not start for why. The instant goes back to the job so
// the next check, in this process or the next, fires it under the job's catch-up and grace settings. A manual run has no instant to
// give back and only records why.
func (s *Scheduler) unstarted(ctx context.Context, cfg *config.Config, id string, at time.Time, why string) {
	_, err := storeOf(cfg).Update(context.WithoutCancel(ctx), id, func(job *Job) error {
		if !at.IsZero() && job.Fired.Equal(at) && job.State != Completed {
			job.NextRunAt, job.Fired = at, time.Time{}
		}
		job.LastFireError, job.LastFireErrorAt = why, time.Now()
		return nil
	})
	if err != nil {
		log.Warn().Str("profile", cfg.Profile()).Str("job", id).Err(err).Msg("Failed to hand a run that did not start back to its job")
		return
	}
	log.Info().Str("profile", cfg.Profile()).Str("job", id).Msg("Scheduled run did not start: " + why)
}
