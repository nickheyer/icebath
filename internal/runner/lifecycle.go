package runner

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How long the claim on a profile's schedules stays let go after its folder was asked to move or go, so no schedule takes it again first
const waive = time.Minute

// Does the work in the background for the profile while icebath runs, such as a job's script before its run: the profile is held from a
// rename or a delete until it returned, and icebath waits for it as it stops. The context ends as icebath stops
func (r *Runner) Go(profile string, work func(ctx context.Context)) {
	r.mu.Lock()
	r.busy[profile]++
	r.mu.Unlock()
	r.background(func() {
		defer func() {
			r.mu.Lock()
			if r.busy[profile]--; r.busy[profile] <= 0 {
				delete(r.busy, profile)
			}
			r.mu.Unlock()
		}()
		work(r.ctx)
	})
}

// Starts the work on a goroutine of its own, which Close waits for when it started before Close began
func (r *Runner) background(work func()) {
	r.mu.Lock()
	waited := !r.closing
	if waited {
		r.group.Add(1)
	}
	r.mu.Unlock()
	go func() {
		if waited {
			defer r.group.Done()
		}
		work()
	}()
}

// Context that ends as icebath stops, for work a feature starts of its own while the server runs
func (r *Runner) Context() context.Context {
	return r.ctx
}

// Longest a stop of a profile waits for the work of the profile it ended, such as a delivery that was waiting to be tried again
const scopeWait = 10 * time.Second

// Work of one profile that a stop of the profile ends, and the wait for it to return
type scope struct {
	ctx    context.Context
	cancel context.CancelFunc
	group  sync.WaitGroup
}

// Does the work in the background for the profile, its context ending as icebath stops or the profile's folder moves or goes, which waits
// for it to return. Unlike Go it never holds the profile from a rename or a delete, so it is for work that may wait long and can be let go,
// such as a delivery tried again later
func (r *Runner) scoped(profile string, work func(ctx context.Context)) {
	r.mu.Lock()
	s := r.scopes[profile]
	if s == nil {
		s = &scope{}
		s.ctx, s.cancel = context.WithCancel(r.ctx)
		r.scopes[profile] = s
	}
	s.group.Add(1)
	r.mu.Unlock()
	r.background(func() {
		defer s.group.Done()
		work(s.ctx)
	})
}

// Ends the scoped work of the profile and waits a while for it to return, so none of it writes into the profile's folder once it moved
func (r *Runner) unscope(profile string) {
	r.mu.Lock()
	s := r.scopes[profile]
	delete(r.scopes, profile)
	r.mu.Unlock()
	if s == nil {
		return
	}
	s.cancel()
	done := make(chan struct{})
	go func() {
		s.group.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(scopeWait):
		log.Warn().Str("profile", profile).Msg("A profile's work did not finish in time when its folder was moved or removed")
	}
}

// Marks this process as the long-lived server, which runs the schedules of every profile no terminal of icebath runs
func (r *Runner) Serve() {
	r.mu.Lock()
	r.serving = true
	r.mu.Unlock()
}

// Sets how to tell whether this process works on a profile. A terminal claims schedules of those profiles only
func (r *Runner) Using(using func(profile string) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.using = using
}

// Whether this process works on the profile. Before Using is called, only the profile it started on
func (r *Runner) Uses(profile string) bool {
	r.mu.Lock()
	using := r.using
	r.mu.Unlock()
	if using == nil {
		return profile == r.config.Profile()
	}
	return using(profile)
}

// Turns schedule claims off or on. A terminal whose server did not answer turns them off and leaves schedules and chat apps to that server
func (r *Runner) Schedules(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unscheduled = !on
	if !on {
		for profile := range r.claims {
			r.letGo(profile)
		}
		for profile := range r.wants {
			r.letGo(profile)
		}
	}
}

// File in the profile's folder of the claim on its schedules
func (r *Runner) claimPath(profile string) string {
	return filepath.Join(r.folder(profile), "schedules"+lockExt)
}

// File in the profile's folder of a terminal of icebath asking for the claim on the profile's schedules
func (r *Runner) wantPath(profile string) string {
	return filepath.Join(r.folder(profile), "schedules.want"+lockExt)
}

// Whether this process runs the profile's schedules (job timers, loops, webhooks) and chat apps. One process holds the claim in the
// profile's folder: a terminal claims the profiles it works on, the server claims the rest. The server gives a claim up when a terminal asks
// for it. A terminal takes one over when the terminal holding it ends
func (r *Runner) Scheduling(profile string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unscheduled {
		r.letGo(profile)
		return false
	}
	own := profile == r.config.Profile()
	if r.using != nil {
		own = r.using(profile)
	}
	if !r.serving && !own {
		r.letGo(profile)
		return false
	}
	if until, ok := r.waived[profile]; ok {
		if time.Now().Before(until) {
			return false
		}
		delete(r.waived, profile)
	}
	// A profile another icebath deleted, even the one this window uses, is let go, so nothing of it is written again where its folder was
	if r.ctx.Err() != nil || !r.config.Exists(profile) {
		r.letGo(profile)
		return false
	}
	if r.serving && r.wanted(profile) {
		// A window of the profile runs its schedules from now on
		r.letGo(profile)
		return false
	}
	if _, ok := r.claims[profile]; ok {
		return true
	}
	release, ok, err := fsx.TryLock(r.claimPath(profile))
	if err != nil {
		return false
	}
	if !ok {
		if !r.serving {
			r.want(profile)
		}
		return false
	}
	r.claims[profile] = release
	if want, ok := r.wants[profile]; ok {
		want()
		delete(r.wants, profile)
	}
	return true
}

// Whether this icebath holds the claim on the profile's schedules now, without taking it
func (r *Runner) Claimed(profile string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.claims[profile]
	return ok
}

// Whether an icebath of this computer runs the schedules of the profile now, this one or another: one holds the claim in its folder
func (r *Runner) Served(profile string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.claims[profile]; ok {
		return true
	}
	// A profile that is not there is served by none, and its folder is not made to find that out
	if !r.config.Exists(profile) {
		return false
	}
	release, ok, err := fsx.TryLock(r.claimPath(profile))
	if err != nil {
		return false
	}
	if ok {
		release()
		return false
	}
	return true
}

// Profiles whose schedules this icebath runs now, each claimed as Scheduling claims it
func (r *Runner) Scheduled() []string {
	names, err := profile.Names(r.config)
	if err != nil {
		log.Warn().Err(err).Msg("Could not list the profiles to run their schedules")
		return nil
	}
	var out []string
	for _, name := range names {
		if r.Scheduling(name) {
			out = append(out, name)
		}
	}
	return out
}

// Holds the ask of this window for the claim on its profile's schedules, which keeps the server off it. Called under the host's lock
func (r *Runner) want(profile string) {
	if _, ok := r.wants[profile]; ok {
		return
	}
	if release, ok, err := fsx.TryLock(r.wantPath(profile)); err == nil && ok {
		r.wants[profile] = release
	}
}

// Whether a terminal of icebath asks for the claim on the profile's schedules now. Called under the host's lock
func (r *Runner) wanted(profile string) bool {
	release, ok, err := fsx.TryLock(r.wantPath(profile))
	if err != nil {
		return false
	}
	if ok {
		release()
		return false
	}
	return true
}

// Lets go of the claim on the profile's schedules and of the ask for it. Called under the host's lock
func (r *Runner) letGo(profile string) {
	if release, ok := r.claims[profile]; ok {
		release()
		delete(r.claims, profile)
	}
	if release, ok := r.wants[profile]; ok {
		release()
		delete(r.wants, profile)
	}
}

// Lets go of the claim on the profile's schedules for a while, its folder about to move or go
func (r *Runner) unclaim(profile string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.letGo(profile)
	r.waived[profile] = time.Now().Add(waive)
}

// Why the profile can't be renamed or deleted now because of runs or background work in this process. Elsewhere covers other processes
func (r *Runner) Holds(profile string) string {
	r.mu.Lock()
	running := r.busy[profile] > 0
	for _, run := range r.live {
		if run.Profile == profile {
			r.mu.Unlock()
			return "The profile has active runs. Stop them in Runs, or wait for them to finish."
		}
	}
	r.mu.Unlock()
	if running {
		return "The profile has background work running, such as a scheduled job's script. Wait for it to finish."
	}
	return ""
}

// Elsewhere returns a refusal when the profile can't be renamed or deleted now because another process is running the profile's jobs. It
// is empty when no other process is running them
func (r *Runner) Elsewhere(profile string) string {
	if r.runsElsewhere(profile) {
		return "Another terminal or the server is running jobs for the " + profile + " profile. Stop them in Runs there, or wait for them to " +
			"finish."
	}
	return ""
}

// Stops the runs of the profile and what the registrants work on of it before its folder moves, and lets go of the claim on its schedules
func (r *Runner) Stop(profile string) error {
	return r.halt(profile, "The profile's folder moved, so the run was stopped.")
}

// Stops what runs of a profile deleted, whose runs went with its folder
func (r *Runner) Delete(profile string) error {
	return r.halt(profile, "The profile was deleted, so the run was stopped.")
}

// Lets go of the claim on the profile's schedules, stops its runs saying why and waits a while for them to end, ends its deliveries waiting
// to be tried again and stops what the registrants work on of it
func (r *Runner) halt(profile, why string) error {
	r.unclaim(profile)
	r.mu.Lock()
	var runs []*Run
	for _, run := range r.live {
		if run.Profile == profile {
			runs = append(runs, run)
		}
	}
	r.mu.Unlock()
	for _, run := range runs {
		run.stop(HaltProfile, why)
	}
	// A run keeps itself in the profile's folder as it ends, so the folder moves or goes once none is left to
	wait := time.NewTimer(scopeWait)
	defer wait.Stop()
	for _, run := range runs {
		select {
		case <-run.over:
			continue
		case <-wait.C:
			log.Warn().Str("profile", profile).Msg("A profile's runs did not finish in time when its folder was moved or removed")
		}
		break
	}
	r.unscope(profile)
	// The ledger of the profile is let go, so it moves or goes with the folder, and opens again where the profile is next used
	r.unledger(profile)
	return r.stopProfile(profile)
}

// Stops the runs going on in a session that was deleted. A session closed keeps its runs
func (r *Runner) release(ctx context.Context, session string) {
	r.mu.Lock()
	var runs []*Run
	for _, run := range r.live {
		if run.Session == session || run.Current() == session {
			runs = append(runs, run)
		}
	}
	r.mu.Unlock()
	for _, run := range runs {
		// Each run looks in the store of its own profile, which may keep sessions elsewhere than the profile in use
		store, err := r.Store(r.Settings(run.Profile))
		if err != nil {
			continue
		}
		if _, err := store.Get(ctx, session); errors.Is(err, sessions.ErrNotFound) {
			run.stop(HaltSession, "The run's session was deleted, so the run was stopped.")
		}
	}
}
