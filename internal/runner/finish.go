package runner

import (
	"time"

	"github.com/rs/zerolog/log"

	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Budgeting hands over what clamps the run drain of the stop in progress, such as launchd's live exit timeout, which a stop a signal
// began has to fit inside.
func (r *Runner) Budgeting(budget func(drain time.Duration) time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.budget = budget
}

// Leashed hands over the time left before the shutdown watchdog ends the stop in progress, which bounds how long runs that finish on
// their own may take: false when no watchdog bounds the stop.
func (r *Runner) Leashed(left func() (time.Duration, bool)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.leashLeft = left
}

// leashed returns the time left before the shutdown watchdog ends the stop in progress, false when nothing bounds it.
func (r *Runner) leashed() (time.Duration, bool) {
	r.mu.Lock()
	left := r.leashLeft
	r.mu.Unlock()
	if left == nil {
		return 0, false
	}
	return left()
}

// finishing returns the names of the sources whose running runs finish on their own when the process stops.
func (r *Runner) finishing() map[string]bool {
	names := map[string]bool{}
	for _, registrant := range r.all() {
		for _, source := range registrant.Sources() {
			if source.Finishes {
				names[source.Name] = true
			}
		}
	}
	return names
}

// finishWait waits for runs that finish on their own until they end, or until the finish floor passes, whichever comes first. The wait
// never reaches into the shutdown watchdog's reserve for the teardown after it: a run cut off there is stopped and recorded, where one
// the watchdog kills mid-write stays marked as running. A floor of zero stops those runs at once.
func (r *Runner) finishWait(runs []*Run) {
	if len(runs) == 0 {
		return
	}
	wait := max(r.config.GetDuration(runnerconfig.FinishFloor), 0)
	if left, bounded := r.leashed(); bounded {
		wait = min(wait, max(left-runnerconfig.FinishReserve, 0))
	}
	if wait <= 0 {
		return
	}
	log.Info().Int("runs", len(runs)).Str("most", strs.Rounded(wait)).Msg("Letting scheduled jobs and API runs finish before shutdown")
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	every := time.NewTicker(drainReport)
	defer every.Stop()
	began := time.Now()
	for _, run := range runs {
		for waiting := true; waiting; {
			select {
			case <-run.driven:
				waiting = false
			case <-deadline.C:
				log.Info().Msg("Scheduled jobs and API runs still running when the finish time ran out are stopped")
				return
			case <-every.C:
				r.draining(time.Since(began), wait)
			}
		}
	}
}

// Deciding hands over what settles what the process stop is for, such as asking the service manager whether it restarts this server,
// which runs as the runner winds down and before Halter registrants are told, so they tell chats that icebath is restarting when it is.
func (r *Runner) Deciding(decide func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.decide = decide
}
