package runner

import (
	"context"
	"slices"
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

// Why the work of the profile waits now, a sentence. Empty while nothing holds it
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
	r.mu.Lock()
	if !slices.Equal(out, r.listed) {
		r.listed = slices.Clone(out)
		r.shift()
	}
	r.mu.Unlock()
	return out
}

// Shifted returns a channel that closes once the profiles Starting lists change or a watched file changes.
// A new profile, a claim that moved, a lifted stop and another icebath that starts or ends each close it.
func (r *Runner) Shifted() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.shifted == nil {
		r.shifted = make(chan struct{})
	}
	return r.shifted
}

// Watch adds files that close Shifted when they change, such as a jobs file another icebath may write.
// The services watch looks at each file when the system reports a change, or every two seconds without a trusted watch.
func (r *Runner) Watch(files func() []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.watching = append(r.watching, files)
}

// WatchDatabases adds database files that close Shifted when they change, and that the watch never opens.
// Closing a second handle on a SQLite file drops the locks SQLite holds on it, so these files get a name watch.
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

// Stops the runs of the profile going on in this icebath, every profile's for an empty one, as a stop of icebath comes into force, why as
// the stop says it. How many it stopped. Runs waiting for their turn wait on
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
	// The profiles the stop held start work again, so Shifted tells those that sleep
	r.shift()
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

// Waits until no stop holds the profile, or the context ended. Whether it may go on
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
