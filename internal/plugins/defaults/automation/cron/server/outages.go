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

// File of the profile's cron folder the holds of its providers are kept in
func (s *Store) holdsPath() string { return filepath.Join(s.dir, outages.File) }

// Holds reads the profile's provider delays from their file
func (s *Scheduler) Holds(cfg *config.Config) *outages.Book {
	data, _ := os.ReadFile(storeOf(cfg).holdsPath())
	return outages.Read(data)
}

// changeHolds applies change to the profile's provider delays under their file's lock, and saves them when change returns nil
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

// Provider the job's runs go to as the settings name it: the job's own when it names a model or a provider, otherwise the one the settings
// give jobs. Empty for the main model's provider
func providerOf(cfg *config.Config, job *Job) string {
	if job.Model != "" || job.Provider != "" {
		return job.Provider
	}
	return cfg.GetString(cronconfig.Provider)
}

// The hold of the book that holds the job at the moment, nil while none does
func holdOf(book *outages.Book, cfg *config.Config, job *Job, now time.Time) *outages.Hold {
	return book.Holding(providerOf(cfg, job), now)
}

// The hold that holds the job of the profile now, as the screens and the checks read it. nil while none does
func (s *Scheduler) Holding(cfg *config.Config, job *Job) *outages.Hold {
	return holdOf(s.Holds(cfg), cfg, job, time.Now())
}

// How the failed run is taken, by the provider host's own kinds of failure: unreachable for a network failure before the model answered a
// call, limited for a rate limit or a quota with the time it lifts. Any other failure, and a run that went well, as neither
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

// Whether the job's ladder of runs again may go on: the setting on, the job recurring, on and not done
func ladderOn(cfg *config.Config, job *Job) bool {
	return cfg.GetBool(cronconfig.RetryUnreachable) && job.Schedule.Recurring() && job.Runnable()
}

// Whether runs of the job missed are made up once: the job's own word, otherwise the profile's setting
func catchesUp(cfg *config.Config, job *Job) bool {
	if job.CatchUp != nil {
		return *job.CatchUp
	}
	return cfg.GetBool(cronconfig.CatchUp)
}

// The schedule as a run set apart from it was set for, so one set for a schedule changed since is told apart
func (s Schedule) key() string {
	switch s.Kind {
	case KindCron:
		return s.Expr
	case KindInterval:
		return s.Every.String()
	}
	return s.Display
}

// Next run of the job by its schedule: its next run, or where that is a run set apart from the schedule, a rung or a run made up, the
// schedule's next after now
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

// Whether a run of the job that can't reach its provider before the model answered is run again by the ladder, so the agent leaves that
// outage to it rather than waiting it out inside the run
func rerun(cfg *config.Config, job *Job, now time.Time) bool {
	if !ladderOn(cfg, job) {
		return false
	}
	_, ok := outages.Rung(job.Retry.Taken(), natural(cfg, job, now), now)
	return ok
}

// Drops the runs set apart from the job's schedule, the rung its ladder waits for and the run made up after a hold, as its schedule, zone
// or state changed under them
func (j *Job) unpark() {
	j.Retry, j.QuotaHoldUntil, j.QuotaHoldExpr = nil, time.Time{}, ""
}

// What a run did to the job's outages, decided as the run is kept: the hold the run's limit started or lengthened and how many other jobs
// it holds, the rungs taken when the ladder ended on this run, and whether a run was set apart from the schedule for the job
type outage struct {
	failure outages.Failure
	// The run fired its schedule rather than ran by hand. And it was the rung of the ladder, or the run made up after a hold, each fired
	// from its parked moment
	fired, retried, recovering bool
	hold                       *outages.Hold
	resets                     time.Time
	others                     int
	ended                      int
	parked                     bool
}

// How the run of the job starts out: whether it fires its schedule, and whether it fires a rung or a run made up
func outageOf(job *Job) outage {
	fired := !job.Fired.IsZero() && job.Fired.After(job.LastRunAt)
	return outage{fired: fired, retried: fired && job.Retry.Fires(job.Fired, job.Schedule.key()),
		recovering: fired && !job.QuotaHoldUntil.IsZero() && job.QuotaHoldUntil.Equal(job.Fired)}
}

// Keeps what the ended run says of its provider: a limit holds the provider's jobs, a run that reached the model lifts the hold of its
// provider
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

// What the run does to the stored job's ladder and to a run made up after its hold, as the run is kept: a rung set apart while the model
// could not be reached, the ladder ended otherwise. A run made up at the hold's end by the misfire rule. The job's next run is the one
// set apart while one waits, its schedule's otherwise
func (o *outage) plan(cfg *config.Config, stored *Job, now time.Time) {
	next := natural(cfg, stored, now)
	stored.Retry, o.ended = outages.Plan(stored.Retry, o.failure, ladderOn(cfg, stored), next, now, stored.Schedule.key())
	// A run made up after a hold is spent once it ran, and dropped by any run but one meeting a limit again, which the new hold holds it
	// through
	if o.recovering || o.failure != outages.Limited || stored.QuotaHoldExpr != stored.Schedule.key() || !stored.Runnable() {
		stored.QuotaHoldUntil, stored.QuotaHoldExpr = time.Time{}, ""
	}
	switch {
	case stored.Retry != nil:
		stored.NextRunAt, o.parked = stored.Retry.At, true
		log.Info().Str("job", stored.ID).Int("rung", stored.Retry.Attempt).Int("rungs", len(outages.Rungs)).
			Time("at", stored.Retry.At).Msg("The model could not be reached before it answered a call, so the job runs again later")
	case !stored.QuotaHoldUntil.IsZero():
		// The run made up that waits already stays the next run
		stored.NextRunAt = stored.QuotaHoldUntil
	case o.hold != nil && stored.Schedule.Recurring() && stored.Runnable() && outages.Recovery(next, o.hold.Until,
		cadence(stored.Schedule, jobZone(stored, zone(cfg))), catchesUp(cfg, stored), o.fired, o.recovering):
		stored.QuotaHoldUntil, stored.QuotaHoldExpr, stored.NextRunAt = o.hold.Until, stored.Schedule.key(), o.hold.Until
		o.parked = true
		log.Info().Str("job", stored.ID).Time("at", o.hold.Until).
			Msg("A job run that hit a provider limit is caught up when the delay ends")
	default:
		if o.ended > 0 {
			log.Warn().Str("job", stored.ID).Int("rungs", o.ended).Time("next", next).
				Msg("The model could still not be reached after the job ran again, so it waits for its next run")
		}
		if stored.Runnable() {
			stored.NextRunAt = next
		}
	}
}

// What the failure's notice says of the ladder and the hold beside the failure, empty for nothing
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

// Characters of a failure the jobs' files keep: enough to tell what went wrong, never unbounded
const keptErrorChars = 2000

// Failure as the jobs' files keep it, which outlive restarts and are backed up and synced: the values the profile holds, its secrets and
// the credentials of addresses masked whatever the profile says, then cut to keptErrorChars
func keptError(cfg *config.Config, failure string) string {
	return strs.Head(scrubbed(cfg, failure, redact.Mode{Force: true, URLs: true}), keptErrorChars)
}

// Text of a job the scheduler keeps or tells of, masked for the profile as the mode says. A masking that fails gives the marker saying so,
// never the text, and the scheduler goes on recording the run
func scrubbed(cfg *config.Config, text string, m redact.Mode) (out string) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("error", fmt.Sprint(p)).Msg("A scheduled job's failure could not be masked, so a marker is kept in its place")
			out = redact.Unavailable
		}
	}()
	return redact.Text(cfg.Profile(), text, m)
}

// Holds the jobs of the provider the run's limit is on until a minute past the time it said it takes requests again: the hold as it is
// after, and how many other jobs of the profile it holds. nil where no provider was named or the hold could not be kept
func (s *Scheduler) holdProvider(ctx context.Context, cfg *config.Config, job *Job, reply runner.Reply, failure string) (*outages.Hold, int) {
	name := cmp.Or(reply.Provider, providerOf(cfg, job))
	if name == "" {
		log.Warn().Str("job", job.ID).Msg("A job hit a provider limit without a provider name, so no jobs are delayed")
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
		log.Warn().Str("job", job.ID).Err(err).Msg("The delay for a provider limit hit by a job could not be saved")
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
		Msg("A provider's usage window closed, so its jobs are delayed until it opens rather than failing on every run")
	// The jobs it holds run next once it ends, which an outside clock is told
	s.changed(cfg)
	return &hold, others
}

// A run of the job that reached its model lifts the hold of its provider, which takes requests again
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
		log.Warn().Str("job", job.ID).Err(err).Msg("Could not lift the delay on a provider after a job reached it again")
		return
	}
	log.Info().Str("job", job.ID).Str("provider", name).Msg("A job reached its model, so the delay on its provider was lifted")
	s.changed(cfg)
}

// Lifts the hold of the provider as a user asks, so its jobs run again at the next look, each missed run as its misfire rule says; the
// hold that was lifted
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
	log.Info().Str("profile", cfg.Profile()).Str("provider", name).Msg("A user lifted the delay on a provider's jobs")
	s.changed(cfg)
	return lifted, nil
}

// Refusal of a hold that is not there
type errNoHold string

func (e errNoHold) Error() string {
	return "No limit is delaying jobs for " + cmp.Or(string(e), "that provider") + ". /cron delays lists the active delays."
}
