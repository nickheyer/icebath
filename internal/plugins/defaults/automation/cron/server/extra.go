package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// A run asked for by hand (a run-now from a chat, the cron job tool, a client, a webhook event, or an external clock's manual fire) is an
// extra run: it serves no scheduled occurrence, so it leaves the job's pending slot and its repeat budget alone. A test run of a reminder
// due in 30 minutes does not complete it, and a job limited to N runs does not lose one. A run-now asked for while the job is running is
// queued on the job and starts once that run ends, in this process or the next.

// Queued is returned when a run-now waits for the job's current run to end.
var Queued = errors.New("Job is already running, so this run is queued. It starts as soon as the current run ends.")

// queuedRun is a run-now claimed from a job by the due check: its one-time context, the chat sessions told its outcome, and the chat
// user it acts for, if one asked for it from a chat app.
type queuedRun struct {
	id     string
	extra  string
	report []string
	author *tools.Author
	place  string
	// asked is the session of the chat that decides whether author may still start the run.
	asked string
	// keys lists event deduplication keys attached to this queued run (Job.QueuedKeys).
	keys []string
}

// keyed returns have with each key of more it does not hold yet added.
func keyed(have, more []string) []string {
	for _, key := range more {
		if !slices.Contains(have, key) {
			have = append(have, key)
		}
	}
	return have
}

// bind makes the chat user who asked for a run-now, if one did, the one a queued run acts for: the latest chat user binds it, as their
// limits are never wider than the local user's. asked is the session of the chat that decides whether they may still start it.
func bind(job *Job, author *tools.Author, place, asked string) {
	if author != nil {
		job.QueuedAuthor, job.QueuedPlace, job.QueuedAsked = author, place, asked
	}
}

// startable reports whether job has a queued run-now that can start now: the run it waited for has ended.
func startable(store *Store, job *Job) bool {
	return !job.Queued.IsZero() && !store.busy(job.ID)
}

// manualRun starts an extra run of job id now, or queues it when the job is already running and returns Queued. session, when set, is
// the chat told the outcome of a queued run, as f.report tells it for a run that starts now.
func (s *Scheduler) manualRun(ctx context.Context, cfg *config.Config, id string, f fire, session string) error {
	f.manual = true
	err := s.launch(cfg, id, f)
	if !errors.Is(err, errRunning) {
		return err
	}
	if _, err := storeOf(cfg).Update(ctx, id, func(job *Job) error {
		if job.Queued.IsZero() {
			job.Queued = time.Now()
		}
		job.ManualRunPrompt = joined(job.ManualRunPrompt, f.extra)
		job.QueuedKeys = keyed(job.QueuedKeys, f.keys)
		bind(job, f.author, f.place, f.asked)
		if session != "" && !slices.Contains(job.QueuedReport, session) {
			job.QueuedReport = append(job.QueuedReport, session)
		}
		return nil
	}); err != nil {
		return err
	}
	// The running run may have ended between the lock check and the save, and the next check then starts the queued run at once.
	s.poke()
	return Queued
}

// dequeued starts a run-now the due check claimed from its job and reports whether it started. When another run took the job's lock in
// between, the run-now goes back on the job so it is not lost.
func (s *Scheduler) dequeued(ctx context.Context, cfg *config.Config, w queuedRun) bool {
	f := fire{extra: w.extra, manual: true, report: s.reporting(cfg, w.id, w.report), author: w.author, place: w.place, asked: w.asked,
		keys: w.keys}
	err := s.launch(cfg, w.id, f)
	if err == nil {
		return true
	}
	if _, uerr := storeOf(cfg).Update(context.WithoutCancel(ctx), w.id, func(job *Job) error {
		if job.Queued.IsZero() {
			job.Queued = time.Now()
		}
		job.ManualRunPrompt = joined(w.extra, job.ManualRunPrompt)
		job.QueuedKeys = keyed(slices.Clone(w.keys), job.QueuedKeys)
		if job.QueuedAuthor == nil {
			bind(job, w.author, w.place, w.asked)
		}
		for _, session := range w.report {
			if !slices.Contains(job.QueuedReport, session) {
				job.QueuedReport = append(job.QueuedReport, session)
			}
		}
		return nil
	}); uerr != nil {
		log.Warn().Str("profile", cfg.Profile()).Str("job", w.id).Err(uerr).Msg("Failed to queue a run-now again after it could not start")
		return false
	}
	log.Info().Str("profile", cfg.Profile()).Str("job", w.id).Err(err).Msg("Queued run-now could not start yet, so it waits for the next check")
	return false
}

// claimQueued takes a run-now still queued on job into the extra run starting now, so one run serves both: it clears the queue on the
// job and returns the run's context and outcome report with the queued ones added.
func (s *Scheduler) claimQueued(ctx context.Context, cfg *config.Config, job *Job, f fire) fire {
	if job.Queued.IsZero() {
		return f
	}
	var extra string
	var sessions, keys []string
	var author *tools.Author
	var place, asked string
	if _, err := storeOf(cfg).Update(ctx, job.ID, func(stored *Job) error {
		extra, sessions, author, place = stored.ManualRunPrompt, stored.QueuedReport, stored.QueuedAuthor, stored.QueuedPlace
		asked, keys = stored.QueuedAsked, stored.QueuedKeys
		stored.Queued, stored.ManualRunPrompt, stored.QueuedReport, stored.QueuedKeys = time.Time{}, "", nil, nil
		stored.QueuedAuthor, stored.QueuedPlace, stored.QueuedAsked = nil, "", ""
		return nil
	}); err != nil {
		log.Debug().Str("profile", cfg.Profile()).Str("job", job.ID).Err(err).Msg("Failed to claim a queued run-now into a manual run")
		return f
	}
	job.Queued, job.ManualRunPrompt, job.QueuedReport, job.QueuedKeys = time.Time{}, "", nil, nil
	job.QueuedAuthor, job.QueuedPlace, job.QueuedAsked = nil, "", ""
	f.extra = joined(extra, f.extra)
	f.keys = keyed(slices.Clone(keys), f.keys)
	// The queued context joins this run, so a chat user it came from binds this run too.
	if f.author == nil && author != nil {
		f.author, f.place, f.asked = author, place, asked
	}
	if queued := s.reporting(cfg, job.ID, sessions); queued != nil {
		own := f.report
		f.report = onceReport(func(ctx context.Context, done Done) {
			if own != nil {
				own(ctx, done)
			}
			queued(ctx, done)
		})
	}
	return f
}

// reporting returns the outcome report that notes a manual run's result into each of sessions, or nil when there are none.
func (s *Scheduler) reporting(cfg *config.Config, id string, sessions []string) func(ctx context.Context, done Done) {
	if len(sessions) == 0 {
		return nil
	}
	return func(ctx context.Context, done Done) {
		for _, session := range sessions {
			s.reportRun(context.WithoutCancel(ctx), cfg, id, session, done)
		}
	}
}

// settleExtra keeps the job's pending slot after an extra run and reports a recurring occurrence the run displaced. A slot that came due
// while the run was in progress fires at once for a one-time job. A recurring job takes its next natural occurrence, as after a scheduled
// run, and the displaced instant is returned so it is booked as missed.
func settleExtra(job *Job, now time.Time, loc *time.Location) time.Time {
	if !job.Runnable() || job.NextRunAt.IsZero() || job.NextRunAt.After(now) {
		return time.Time{}
	}
	if job.Schedule.Kind == KindOnce {
		job.NextRunAt = now
		return time.Time{}
	}
	passed := job.NextRunAt
	next, err := NextRun(job.Schedule, time.Time{}, now, jobZone(job, loc), job.Repeat.Completed)
	if err != nil || next.IsZero() {
		return time.Time{}
	}
	job.NextRunAt = next
	return passed
}

// joined appends more to text as a new paragraph, skipping empty parts.
func joined(text, more string) string {
	return strings.TrimSpace(strings.TrimSpace(text) + "\n\n" + strings.TrimSpace(more))
}
