package server

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/outages"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// holdsPath returns the path to the profile's provider holds file.
func (s *Store) holdsPath() string { return filepath.Join(s.dir, outages.File) }

// Holds loads the profile's active provider holds from disk.
func (s *Scheduler) Holds(cfg *config.Config) *outages.Book {
	data, _ := os.ReadFile(storeOf(cfg).holdsPath())
	return outages.Read(data)
}

// changeHolds locks, loads, mutates, and persists the profile's provider rate-limit delays.
func (s *Store) changeHolds(ctx context.Context, change func(book *outages.Book) error) error {
	release, err := fsx.Lock(ctx, filepath.Join(s.dir, ".holds.lock"), lockWait)
	if err != nil {
		return err
	}
	defer release()
	data, _ := os.ReadFile(s.holdsPath())
	book := outages.Read(data)
	if err := change(book); err != nil {
		return err
	}
	return fsx.Write(s.holdsPath(), book.Bytes(), 0o600)
}

// providerOf returns the effective provider name for job, or empty to use the profile's primary provider.
func providerOf(cfg *config.Config, job *Job) string {
	if job.Model != "" || job.Provider != "" {
		return job.Provider
	}
	return cfg.GetString(cronconfig.Provider)
}

// holdOf returns any active delay affecting job at now, or nil.
func holdOf(book *outages.Book, cfg *config.Config, job *Job, now time.Time) *outages.Hold {
	return book.Holding(providerOf(cfg, job), now)
}

// Holding returns any active provider delay currently delaying job.
func (s *Scheduler) Holding(cfg *config.Config, job *Job) *outages.Hold {
	return holdOf(s.Holds(cfg), cfg, job, time.Now())
}

// failureOf classifies a failed run as Unreachable, Limited, or Other based on the provider error.
func failureOf(result outcome, ran *runner.Run) outages.Failure {
	if result.status != statusError || ran == nil {
		return outages.Other
	}
	switch reply := ran.Reply; provider.ErrorKind(reply.Cause) {
	case provider.ErrNetwork:
		if reply.Answered == 0 {
			return outages.Unreachable
		}
	case provider.ErrRateLimit, provider.ErrQuota:
		if !reply.Resets.IsZero() {
			return outages.Limited
		}
	}
	return outages.Other
}

// ladderOn reports whether unreachable-retry backoff is enabled for job.
func ladderOn(cfg *config.Config, job *Job) bool {
	return cfg.GetBool(cronconfig.RetryUnreachable) && job.Schedule.Recurring() && job.Runnable()
}

// catchesUp reports whether missed runs for job should be caught up.
func catchesUp(cfg *config.Config, job *Job) bool {
	if job.CatchUp != nil {
		return *job.CatchUp
	}
	return cfg.GetBool(cronconfig.CatchUp)
}

// key returns a canonical identifier for s so parked retries or holds detect schedule changes.
func (s Schedule) key() string {
	switch s.Kind {
	case KindCron:
		return s.Expr
	case KindInterval:
		return s.Every.String()
	}
	return s.Display
}

// natural returns the job's scheduled next run time, ignoring any parked retry or quota hold override.
func natural(cfg *config.Config, job *Job, now time.Time) time.Time {
	parked := job.Retry != nil && job.NextRunAt.Equal(job.Retry.At) || !job.QuotaHoldUntil.IsZero() && job.NextRunAt.Equal(job.QuotaHoldUntil)
	if !parked || !job.Schedule.Recurring() {
		return job.NextRunAt
	}
	next, err := NextRun(job.Schedule, time.Time{}, now, jobZone(job, zone(cfg)), job.Repeat.Completed)
	if err != nil {
		return time.Time{}
	}
	return next
}

// rerun reports whether unreachable failures should be retried via the backoff ladder instead of inside the run.
func rerun(cfg *config.Config, job *Job, now time.Time) bool {
	if !ladderOn(cfg, job) {
		return false
	}
	_, ok := outages.Rung(job.Retry.Taken(), natural(cfg, job, now), now)
	return ok
}

// unpark clears any pending retry or quota-hold override from the job.
func (j *Job) unpark() {
	j.Retry, j.QuotaHoldUntil, j.QuotaHoldExpr = nil, time.Time{}, ""
}

// outage tracks outage-related state changes during a single job run.
type outage struct {
	failure outages.Failure
	// fired indicates a scheduled fire; retried and recovering indicate a parked retry or quota catch-up.
	fired, retried, recovering bool
	hold                       *outages.Hold
	resets                     time.Time
	others                     int
	ended                      int
	parked                     bool
}

// outageOf initializes outage tracking flags for a starting job run.
func outageOf(job *Job) outage {
	fired := !job.Fired.IsZero() && job.Fired.After(job.LastRunAt)
	return outage{fired: fired, retried: fired && job.Retry.Fires(job.Fired, job.Schedule.key()),
		recovering: fired && !job.QuotaHoldUntil.IsZero() && job.QuotaHoldUntil.Equal(job.Fired)}
}

// outaged updates provider delays after a run completes based on whether it hit a rate limit or reached a model.
func (s *Scheduler) outaged(ctx context.Context, cfg *config.Config, job *Job, ran *runner.Run, result outcome, o *outage) {
	o.failure = failureOf(result, ran)
	switch {
	case o.failure == outages.Limited:
		o.hold, o.others = s.holdProvider(ctx, cfg, job, ran.Reply, result.failure)
		o.resets = ran.Reply.Resets
	case ran != nil && ran.Reply.Answered > 0:
		s.reached(ctx, cfg, job)
	}
}

// plan updates the stored job's retry ladder, quota catch-up, and NextRunAt after a run.
func (o *outage) plan(cfg *config.Config, stored *Job, now time.Time) {
	next := natural(cfg, stored, now)
	stored.Retry, o.ended = outages.Plan(stored.Retry, o.failure, ladderOn(cfg, stored), next, now, stored.Schedule.key())
	// Clear any completed or invalidated quota catch-up unless the job hit another limit on the same schedule.
	if o.recovering || o.failure != outages.Limited || stored.QuotaHoldExpr != stored.Schedule.key() || !stored.Runnable() {
		stored.QuotaHoldUntil, stored.QuotaHoldExpr = time.Time{}, ""
	}
	switch {
	case stored.Retry != nil:
		stored.NextRunAt, o.parked = stored.Retry.At, true
		log.Info().Str("job", stored.ID).Int("rung", stored.Retry.Attempt).Int("rungs", len(outages.Rungs)).
			Time("at", stored.Retry.At).Msg("Model unreachable before responding; scheduling job retry")
	case !stored.QuotaHoldUntil.IsZero():
		// Preserve the existing quota catch-up run time.
		stored.NextRunAt = stored.QuotaHoldUntil
	case o.hold != nil && stored.Schedule.Recurring() && stored.Runnable() && outages.Recovery(next, o.hold.Until,
		cadence(stored.Schedule, jobZone(stored, zone(cfg))), catchesUp(cfg, stored), o.fired, o.recovering):
		stored.QuotaHoldUntil, stored.QuotaHoldExpr, stored.NextRunAt = o.hold.Until, stored.Schedule.key(), o.hold.Until
		o.parked = true
		log.Info().Str("job", stored.ID).Time("at", o.hold.Until).
			Msg("Job run hit provider limit; scheduling catch-up after delay")
	default:
		if o.ended > 0 {
			log.Warn().Str("job", stored.ID).Int("rungs", o.ended).Time("next", next).
				Msg("Model still unreachable after retries; waiting for next scheduled run")
		}
		if stored.Runnable() {
			stored.NextRunAt = next
		}
	}
}

// said formats retry and delay details to append to a job failure notification.
func (o *outage) said(cfg *config.Config, job *Job, now time.Time) string {
	var lines []string
	if o.ended > 0 {
		lines = append(lines, outages.Spent(o.ended))
	}
	if o.hold != nil {
		lines = append(lines, outages.Notice(o.resets, o.hold.Until.In(jobZone(job, zone(cfg))), now, job.Schedule.Recurring(), o.others))
	}
	return strings.Join(lines, "\n\n")
}

// keptErrorChars caps the length of persisted failure messages.
const keptErrorChars = 2000

// keptError redacts secrets and credentials unconditionally and truncates failure to keptErrorChars.
func keptError(cfg *config.Config, failure string) string {
	return strs.Head(scrubbed(cfg, failure, redact.Mode{Force: true, URLs: true}), keptErrorChars)
}

// scrubbed redacts sensitive text for cfg, returning redact.Unavailable if redaction panics.
func scrubbed(cfg *config.Config, text string, m redact.Mode) (out string) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("error", fmt.Sprint(p)).Msg("Failed to redact scheduled job failure; storing placeholder marker")
			out = redact.Unavailable
		}
	}()
	return redact.Text(cfg.Profile(), text, m)
}

// holdProvider records a provider rate-limit or quota delay and returns the delay plus the count of other affected jobs.
func (s *Scheduler) holdProvider(ctx context.Context, cfg *config.Config, job *Job, reply runner.Reply, failure string) (*outages.Hold, int) {
	name := cmp.Or(reply.Provider, providerOf(cfg, job))
	if name == "" {
		log.Warn().Str("job", job.ID).Msg("Job hit provider limit without provider name; skipping delay")
		return nil, 0
	}
	now := time.Now()
	var hold outages.Hold
	err := storeOf(cfg).changeHolds(ctx, func(book *outages.Book) error {
		h, _ := book.Hold(outages.Hold{Provider: name, Until: outages.Until(reply.Resets), Job: job.ID, Kind: reply.Cause,
			Error: keptError(cfg, failure), Main: providerOf(cfg, job) == ""}, now)
		hold = *h
		return nil
	})
	if err != nil {
		log.Warn().Str("job", job.ID).Err(err).Msg("Failed to save provider limit delay")
		return nil, 0
	}
	others := 0
	if jobs, err := storeOf(cfg).Load(); err == nil {
		book := s.Holds(cfg)
		for _, other := range jobs {
			if h := holdOf(book, cfg, other, now); other.ID != job.ID && other.Runnable() && h != nil && h.Provider == hold.Provider {
				others++
			}
		}
	}
	log.Warn().Str("job", job.ID).Str("provider", name).Time("until", hold.Until).Int("others", others).
		Msg("Provider usage limit reached; delaying affected jobs until reset")
	// Notify any external clock that affected job next-run times changed.
	s.changed(cfg)
	return &hold, others
}

// reached lifts any active delay on job's provider after a successful model response.
func (s *Scheduler) reached(ctx context.Context, cfg *config.Config, job *Job) {
	h := s.Holding(cfg, job)
	if h == nil {
		return
	}
	name := h.Provider
	if err := storeOf(cfg).changeHolds(ctx, func(book *outages.Book) error {
		book.Lift(name)
		return nil
	}); err != nil {
		log.Warn().Str("job", job.ID).Err(err).Msg("Failed to lift provider delay after successful model response")
		return
	}
	log.Info().Str("job", job.ID).Str("provider", name).Msg("Job reached model; lifted provider delay")
	s.changed(cfg)
}

// Lift removes an active delay for provider name on user request and returns the lifted entry.
func (s *Scheduler) Lift(ctx context.Context, cfg *config.Config, name string) (*outages.Hold, error) {
	var lifted *outages.Hold
	err := storeOf(cfg).changeHolds(ctx, func(book *outages.Book) error {
		h := book.Of(name)
		if h == nil || !time.Now().Before(h.Until) {
			return errNoHold(name)
		}
		copied := *h
		lifted = &copied
		book.Lift(name)
		return nil
	})
	if err != nil {
		return nil, err
	}
	log.Info().Str("profile", cfg.Profile()).Str("provider", name).Msg("User lifted provider delay")
	s.changed(cfg)
	return lifted, nil
}

// errNoHold indicates that no active delay exists for the requested provider.
type errNoHold string

func (e errNoHold) Error() string {
	return "No active delay for " + cmp.Or(string(e), "that provider") + ". Run /cron delays to list active delays."
}
