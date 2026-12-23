package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// The built-in scheduler writes a heartbeat into each profile's job store on every check, so any icebath, not only the one scheduling the
// profile, can tell whether checks are happening, whether they succeed, and why they fail. The schedule lock only proves a process holds
// the profile, and the heartbeat shows its checks are still running.

// Ticker is the scheduler heartbeat of a profile's job store.
type Ticker struct {
	// PID and Host identify the icebath that wrote the heartbeat.
	PID  int    `json:"pid"`
	Host string `json:"host"`
	// Beat is when its last check started, and Good when a check last read every job without error.
	Beat time.Time `json:"beat"`
	Good time.Time `json:"good,omitzero"`
	// Error is the error the last failed check hit. It clears on the next good check.
	Error string `json:"error,omitempty"`
	// Next is when the scheduler planned its next check, and Waits reports that it waits for a job change instead: the built-in
	// scheduler sleeps until the next job is due, so a quiet profile's heartbeat can be old without anything being wrong.
	Next  time.Time `json:"next,omitzero"`
	Waits bool      `json:"waits,omitempty"`
}

// tickerFile is the heartbeat file name inside a profile's cron folder.
const tickerFile = "ticker.json"

func (s *Store) tickerPath() string { return filepath.Join(s.dir, tickerFile) }

// beat records a check of cfg's jobs in the profile's heartbeat: good when the store was read, with fault when the check failed.
func (s *Scheduler) beat(cfg *config.Config, good bool, fault error) {
	store := storeOf(cfg)
	if !fsx.IsDir(store.dir) {
		// A profile without jobs has no job store, and a heartbeat would create one.
		return
	}
	now := time.Now()
	host, _ := os.Hostname()
	last, _ := readTicker(store)
	beat := Ticker{PID: os.Getpid(), Host: host, Beat: now}
	if last != nil && last.PID == beat.PID && last.Host == host {
		beat.Good, beat.Next, beat.Waits = last.Good, last.Next, last.Waits
	}
	switch {
	case fault != nil:
		beat.Error = strs.Full(fault.Error())
	case good:
		beat.Good = now
	}
	data, err := json.Marshal(beat)
	if err == nil {
		err = fsx.Replace(store.tickerPath(), data, 0o600)
	}
	if err != nil {
		log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Failed to write the scheduler heartbeat")
	}
}

// readTicker returns the heartbeat in store, or nil when none was written.
func readTicker(store *Store) (*Ticker, error) {
	data, err := os.ReadFile(store.tickerPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var beat Ticker
	if err := json.Unmarshal(data, &beat); err != nil {
		return nil, fmt.Errorf("The scheduler heartbeat %s could not be read: %w.", store.tickerPath(), err)
	}
	return &beat, nil
}

// Alive reports whether the icebath that wrote the heartbeat is still running. A writer on another host cannot be checked, so it counts
// as alive while its heartbeat stays fresh.
func (t *Ticker) Alive() bool {
	if t == nil || t.PID <= 0 {
		return false
	}
	host, err := os.Hostname()
	if err != nil || host != t.Host {
		return true
	}
	return t.PID == os.Getpid() || !proc.Gone(t.PID)
}

// Fresh reports whether at is recent enough, given the check period every, that checks are still happening: three missed checks and
// some slack.
func Fresh(at time.Time, every time.Duration, now time.Time) bool {
	return !at.IsZero() && now.Sub(at) <= 3*max(every, time.Second)+20*time.Second
}

// Current reports whether the scheduler that wrote the heartbeat is keeping to its plan: it waits for a job change, or its planned next
// check is not overdue by more than three check periods and some slack. Without a plan, the last check must be recent.
func (t *Ticker) Current(every time.Duration, now time.Time) bool {
	switch {
	case t == nil:
		return false
	case t.Waits:
		return true
	case !t.Next.IsZero():
		return !now.After(t.Next.Add(3*max(every, time.Second) + 20*time.Second))
	}
	return Fresh(t.Beat, every, now)
}

// planned records the scheduler's next check in the heartbeat of every profile this process checks: zero when it waits for a job change.
func (s *Scheduler) planned(next time.Time) {
	host, _ := os.Hostname()
	for _, profile := range s.host.Starting() {
		store := storeOf(s.config.In(profile))
		beat, err := readTicker(store)
		if err != nil || beat == nil || beat.PID != os.Getpid() || beat.Host != host {
			continue
		}
		if beat.Next.Equal(next) && beat.Waits == next.IsZero() {
			continue
		}
		beat.Next, beat.Waits = next, next.IsZero()
		data, err := json.Marshal(beat)
		if err == nil {
			err = fsx.Replace(store.tickerPath(), data, 0o600)
		}
		if err != nil {
			log.Debug().Str("profile", profile).Err(err).Msg("Failed to record the next scheduler check")
		}
	}
}

// Fix returns what to do about the heartbeat's error, or empty when it has none.
func (t *Ticker) Fix(dir string) string {
	switch {
	case t == nil || t.Error == "":
		return ""
	case strings.Contains(strings.ToLower(t.Error), "permission denied"):
		return "Make " + dir + " and the files in it owned and writable by the user icebath runs as, for example after a command run as " +
			"another user rewrote jobs.json."
	case clocks.Exhausted(errors.New(t.Error)):
		return "icebath ran out of open files. Raise the open-file limit for the icebath service, then restart icebath."
	}
	return "Check the icebath log for the failed job check. The next check retries on its own."
}

// Tick checks cfg's jobs now and starts the runs that are due, as the scheduler's own check would. A paused profile is refused, because
// its jobs are held on purpose.
func (s *Scheduler) Tick(ctx context.Context, cfg *config.Config) (int, error) {
	if why := s.host.Held(cfg.Profile()); why != "" {
		return 0, fmt.Errorf("Scheduled jobs are paused for this profile (%s), so nothing was started. Resume them first.", strs.Line(why))
	}
	read, started := s.due(ctx, cfg, false)
	if !read {
		return 0, errors.New("The job store could not be read, so nothing was started. Run /cron doctor to see why.")
	}
	return started, nil
}

// Standing is the scheduling status of a profile: who serves it, its heartbeat, its job store, and its jobs.
type Standing struct {
	// Served reports that a scheduler in this or another icebath checks the profile's jobs.
	Served bool
	// Scheduler is the serving scheduler's display name, and Problem why the built-in one stands in for a configured external one.
	Scheduler, Problem string
	// Inside reports that the built-in scheduler fires the jobs, so its heartbeat is expected.
	Inside bool
	// Ticker is the heartbeat, nil when no check has run for the profile yet. Fresh and Alive judge it, and Fix says what to do.
	Ticker       *Ticker
	Fresh, Alive bool
	Fix          string
	Store        StoreReport
	// Active counts enabled jobs, Running the ones running now, and Overdue enabled jobs past their due time that have not run.
	Active, Running, Overdue int
	// Next is the enabled job with the earliest next run, or nil.
	Next *Job
	// Lines is a plain report of the above, one finding per line.
	Lines []string
}

// OverdueSlack is how far past its due time an enabled job must be before status, lists, and the doctor call it overdue: a busy check can
// start a run a few minutes late.
const OverdueSlack = 15 * time.Minute

// Status reports whether cfg's jobs are being scheduled.
func (s *Scheduler) Status(ctx context.Context, cfg *config.Config) (Standing, error) {
	now := time.Now()
	store := storeOf(cfg)
	var out Standing
	// The store is probed before jobs are read: reading can fail on a store that cannot be written.
	out.Store = s.StoreHealth(cfg)
	if !out.Store.Writable {
		out.Lines = append(out.Lines, "The job store is not writable, so due runs are held: "+out.Store.Error+" "+out.Store.Fix)
	}
	jobs, err := s.List(cfg)
	if err != nil && out.Store.Writable {
		return out, err
	}
	clock, why := s.Clock(cfg)
	out.Scheduler, out.Problem, out.Inside = clock.Title, why, clock.Inside
	if why != "" {
		out.Lines = append(out.Lines, "The built-in scheduler stands in for "+cfg.GetString(cronconfig.Scheduler)+": "+why)
	}
	every := s.config.GetDuration(cronconfig.Tick)
	out.Ticker, _ = readTicker(store)
	out.Served = s.Served(cfg)
	if out.Ticker != nil {
		out.Fresh, out.Alive = out.Ticker.Current(every, now), out.Ticker.Alive()
		out.Fix = out.Ticker.Fix(store.dir)
	}
	switch {
	case !clock.Inside:
		out.Served = true
		out.Lines = append(out.Lines, "Jobs are fired by "+cmp.Or(clock.Title, clock.Name)+", so no built-in heartbeat is expected.")
	case !out.Served && out.Ticker != nil && out.Fresh && out.Alive:
		// A process scheduling the profile through another lock folder still writes its heartbeat here.
		out.Served = true
		fallthrough
	case out.Served:
		out.Lines = append(out.Lines, s.tickerLines(out, every, now)...)
	default:
		line := "No icebath is scheduling this profile, so its jobs will not run. Start icebath, or use the profile from your icebath " +
			"client."
		if out.Ticker != nil && !out.Ticker.Beat.IsZero() {
			line += " Jobs were last checked " + strs.Span(now.Sub(out.Ticker.Beat).Round(time.Second)) + " ago, and runs that came due " +
				"since then have not started."
		}
		out.Lines = append(out.Lines, line)
	}
	for _, job := range jobs {
		if !job.Runnable() {
			continue
		}
		out.Active++
		if s.Running(cfg, job.ID) {
			out.Running++
		}
		if !job.NextRunAt.IsZero() && now.Sub(job.NextRunAt) > OverdueSlack && s.Holding(cfg, job) == nil {
			out.Overdue++
		}
		if !job.NextRunAt.IsZero() && (out.Next == nil || job.NextRunAt.Before(out.Next.NextRunAt)) {
			out.Next = job
		}
	}
	switch {
	case out.Active == 0:
		out.Lines = append(out.Lines, "No active jobs.")
	default:
		line := strs.Count(out.Active, "active job")
		if out.Running > 0 {
			line += ", " + strs.Number(float64(out.Running)) + " running now"
		}
		out.Lines = append(out.Lines, line+".")
		if out.Next != nil {
			when := "Next run: " + out.Next.Title() + " at " + out.Next.NextRunAt.Local().Format(time.DateTime)
			if late := now.Sub(out.Next.NextRunAt); late > OverdueSlack {
				when += ", overdue by " + strs.Span(late.Round(time.Minute))
			}
			out.Lines = append(out.Lines, when+".")
		}
		if out.Overdue > 0 {
			out.Lines = append(out.Lines, strs.Agreeing(out.Overdue, "job", "is", "are")+" past due without running.")
		}
	}
	return out, nil
}

// tickerLines judges the heartbeat of a profile that a process holds: never written, stalled, failing, or healthy.
func (s *Scheduler) tickerLines(out Standing, every time.Duration, now time.Time) []string {
	t := out.Ticker
	switch {
	case t == nil:
		return []string{"An icebath holds this profile's schedules, but its scheduler has not checked the jobs yet. If icebath just " +
			"started, wait a minute and look again. Otherwise restart icebath."}
	case !out.Alive:
		return []string{"The icebath that last checked this profile's jobs is no longer running, and none has taken over yet. Jobs may " +
			"not be running, so restart icebath."}
	case !out.Fresh:
		return []string{"The scheduler looks stalled: its last check was " + strs.Span(now.Sub(t.Beat).Round(time.Second)) + " ago, and " +
			"it planned the next one for " + t.Next.Local().Format(time.DateTime) + ". Jobs may not be running, so restart icebath."}
	case t.Error != "":
		since := "since it started"
		if !t.Good.IsZero() {
			since = "since " + t.Good.Local().Format(time.DateTime)
		}
		return []string{"The scheduler is running, but its checks have failed " + since + ". Last error: " + t.Error, out.Fix}
	}
	line := fmt.Sprintf("The scheduler is running (process %d", t.PID)
	if host, _ := os.Hostname(); t.Host != "" && t.Host != host {
		line += " on " + t.Host
	}
	return []string{line + "), and jobs were last checked " + strs.Span(now.Sub(t.Beat).Round(time.Second)) + " ago."}
}
