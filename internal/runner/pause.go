package runner

import (
	"context"
	"slices"
	"time"
)

// HaltPaused indicates a run was stopped because icebath was paused.
const HaltPaused = "paused"

// Pausing registers the callback that returns the pause reason for a profile, or empty if not paused.
func (r *Runner) Pausing(held func(profile string) string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.holding = held
}

// Held returns the pause reason for profile, or empty if the profile is not paused.
func (r *Runner) Held(profile string) string {
	r.mu.Lock()
	held := r.holding
	r.mu.Unlock()
	if held == nil {
		return ""
	}
	return held(profile)
}

// heldLocked returns the pause reason for profile while r.mu is already held.
func (r *Runner) heldLocked(profile string) string {
	if r.holding == nil {
		return ""
	}
	return r.holding(profile)
}

// Starts reports whether this process owns schedules for profile and the profile is not paused.
func (r *Runner) Starts(profile string) bool {
	return r.Scheduling(profile) && r.Held(profile) == ""
}

// Starting returns the profiles that have schedules owned by this process and are not paused.
func (r *Runner) Starting() []string {
	var out []string
	for _, profile := range r.Scheduled() {
		if r.Held(profile) == "" {
			out = append(out, profile)
		}
	}
	r.mu.Lock()
	if !slices.Equal(out, r.listed) {
		r.listed = slices.Clone(out)
		r.shift()
	}
	r.mu.Unlock()
	return out
}

// Shifted returns a channel that closes when the list from Starting changes or a watched file changes.
func (r *Runner) Shifted() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.shifted == nil {
		r.shifted = make(chan struct{})
	}
	return r.shifted
}

// Watch registers a callback returning files that close Shifted when modified.
func (r *Runner) Watch(files func() []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.watching = append(r.watching, files)
}

// WatchDatabases registers database files monitored by path name (without opening handles) to close Shifted on change.
func (r *Runner) WatchDatabases(files func() []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dbWatching = append(r.dbWatching, files)
}

// shift closes the channel from Shifted while r.mu is locked.
func (r *Runner) shift() {
	if r.shifted != nil {
		close(r.shifted)
		r.shifted = nil
	}
}

// watched returns the files that the Watch functions list now.
func (r *Runner) watched() []string {
	r.mu.Lock()
	lists := slices.Clone(r.watching)
	r.mu.Unlock()
	return joinedFiles(lists)
}

// watchedDatabases returns the files that the WatchDatabases functions list now.
func (r *Runner) watchedDatabases() []string {
	r.mu.Lock()
	lists := slices.Clone(r.dbWatching)
	r.mu.Unlock()
	return joinedFiles(lists)
}

// joinedFiles joins the files that each function lists now.
func joinedFiles(lists []func() []string) []string {
	var files []string
	for _, list := range lists {
		files = append(files, list()...)
	}
	return files
}

// Halt stops all running runs for profile (or all profiles if empty) with HaltPaused and returns the count stopped.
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

// Unheld wakes queued runs and pending deliveries after a pause is lifted.
func (r *Runner) Unheld() {
	r.mu.Lock()
	close(r.freed)
	r.freed = make(chan struct{})
	// Notify watchers that paused profiles can resume scheduling.
	r.shift()
	r.mu.Unlock()
	r.nudge()
}

// Awaiting returns the count of queued runs for profile grouped by source.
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

// unheld blocks until profile is no longer paused or ctx is canceled, returning false on cancellation.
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
