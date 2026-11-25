package runner

import (
	"context"
	"time"
)

// Why a stop of icebath stopped a run going on, which features that start runs read as work cut off that waits its turn again
const HaltPaused = "paused"

// Hands over what holds the work of a profile while icebath is paused, the emergency stop: why the work of the profile waits, a sentence,
// empty while nothing holds it. Runs then wait for their turn and deliveries wait to go
func (r *Runner) Pausing(held func(profile string) string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.holding = held
}

// Why the work of the profile waits now, a sentence; empty while nothing holds it
func (r *Runner) Held(profile string) string {
	r.mu.Lock()
	held := r.holding
	r.mu.Unlock()
	if held == nil {
		return ""
	}
	return held(profile)
}

// Whether this icebath starts work of the profile on its own now: its schedules are this icebath's to run, and no stop holds it
func (r *Runner) Starts(profile string) bool {
	return r.Scheduling(profile) && r.Held(profile) == ""
}

// Profiles whose schedules this icebath runs and whose work no stop holds now: those its schedules start work for
func (r *Runner) Starting() []string {
	var out []string
	for _, profile := range r.Scheduled() {
		if r.Held(profile) == "" {
			out = append(out, profile)
		}
	}
	return out
}

// Stops the runs of the profile going on in this icebath, every profile's for an empty one, as a stop of icebath comes into force, why as
// the stop says it; how many it stopped. Runs waiting for their turn wait on
func (r *Runner) Halt(profile, why string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	stopped := 0
	for _, run := range r.live {
		if (profile == "" || run.Profile == profile) && run.State == Running {
			run.stop(HaltPaused, why)
			stopped++
		}
	}
	return stopped
}

// Wakes the runs waiting for their turn and the deliveries waiting to go, as a stop is lifted
func (r *Runner) Unheld() {
	r.mu.Lock()
	close(r.freed)
	r.freed = make(chan struct{})
	r.mu.Unlock()
	r.nudge()
}

// Runs of the profile waiting for their turn now in this icebath, by the source that started each
func (r *Runner) Awaiting(profile string) map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	waiting := map[string]int{}
	for _, run := range r.live {
		if run.Profile == profile && run.State == Waiting {
			waiting[run.Source]++
		}
	}
	return waiting
}

// Waits until no stop holds the profile, or the context ended; whether it may go on
func (r *Runner) unheld(ctx context.Context, profile string) bool {
	for r.Held(profile) != "" {
		r.mu.Lock()
		freed := r.freed
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-freed:
		case <-time.After(placeWait):
		}
	}
	return true
}
