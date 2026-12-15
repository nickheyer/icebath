package runner

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// waive is how long a schedule claim stays released after a profile move or deletion begins.
const waive = time.Minute

// Go runs work in the background for profile, blocking profile rename/deletion and runner shutdown until it completes.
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

// background runs work on a new goroutine tracked by Close if started before shutdown began.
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

// Context returns the runner's shutdown context.
func (r *Runner) Context() context.Context {
	return r.ctx
}

// scopeWait is the maximum wait for scoped profile background tasks during profile shutdown.
const scopeWait = 10 * time.Second

// scope tracks cancelable background tasks tied to a single profile.
type scope struct {
	ctx    context.Context
	cancel context.CancelFunc
	group  sync.WaitGroup
}

// scoped runs background work tied to profile's lifecycle; its context is canceled on runner shutdown or profile move/deletion.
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

// unscope cancels scoped work for profile and waits up to scopeWait so nothing writes to a moved or deleted profile directory.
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
		log.Warn().Str("profile", profile).Msg("Profile background work timed out during profile move or removal")
	}
}

// Serve marks this process as the long-lived server, which claims schedules for any profile not claimed by a terminal.
func (r *Runner) Serve() {
	r.mu.Lock()
	r.serving = true
	r.mu.Unlock()
}

// Dedicated marks whether this process may request schedule handoffs from a serving host before Serve runs.
func (r *Runner) Dedicated(on bool) {
	r.mu.Lock()
	r.dedicated = on
	if !on && !r.serving {
		for profile, release := range r.wants {
			delete(r.blocked, profile)
			release()
			delete(r.wants, profile)
		}
	}
	r.mu.Unlock()
}

// Using registers a predicate reporting whether this process actively uses a profile and should claim its schedules.
func (r *Runner) Using(using func(profile string) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.using = using
}

// Uses reports whether this process is actively using profile.
func (r *Runner) Uses(profile string) bool {
	r.mu.Lock()
	using := r.using
	r.mu.Unlock()
	if using == nil {
		return profile == r.config.Profile()
	}
	return using(profile)
}

// Schedules enables or disables schedule claiming for this process. A client connected to an external server disables local claims.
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

// claimPath returns the schedule ownership lock path for profile.
func (r *Runner) claimPath(profile string) string {
	return filepath.Join(r.folder(profile), "schedules"+lockExt)
}

// wantPath returns the handoff request lock path used by a terminal claiming profile from the server.
func (r *Runner) wantPath(profile string) string {
	return filepath.Join(r.folder(profile), "schedules.want"+lockExt)
}

// awayFrom reports whether the profile in the folder dir is marked as running on another host, which then runs its schedules, chat apps
// and scripts instead of this one.
func awayFrom(dir string) bool {
	return profile.AwayAt(dir) != nil
}

// Scheduling reports whether this process owns schedule execution for profile, acquiring or yielding the file lock as needed.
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
	// Release claims on deleted profiles so nothing recreates their directories.
	if r.ctx.Err() != nil || !r.config.Exists(profile) {
		r.letGo(profile)
		return false
	}
	// A profile marked as running elsewhere has its schedules, chat apps and watchers run by that host, never here.
	if awayFrom(r.config.ProfileDir(profile)) {
		r.letGo(profile)
		return false
	}
	if r.serving && r.wanted(profile) {
		// Yield schedule ownership to the requesting terminal process.
		r.letGo(profile)
		return false
	}
	if _, ok := r.claims[profile]; ok {
		return true
	}
	path := r.claimPath(profile)
	release, ok, err := fsx.TryLock(path)
	if err != nil {
		r.block(profile, path, err)
		return false
	}
	delete(r.blocked, profile)
	if !ok {
		if !r.serving && r.dedicated {
			r.want(profile)
		}
		return false
	}
	r.claims[profile] = release
	r.reclaimed()
	if want, ok := r.wants[profile]; ok {
		want()
		delete(r.wants, profile)
	}
	return true
}

// Claimed reports whether this process currently holds the schedule lock for profile without acquiring it.
func (r *Runner) Claimed(profile string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.claims[profile]
	return ok
}

// Served reports whether any local icebath process currently holds the schedule lock for profile. A lock file that cannot be probed
// may be held, so it answers true: an unknown owner is never reported as no owner.
func (r *Runner) Served(profile string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.claims[profile]; ok {
		return true
	}
	// Missing profiles are unserved; the probe never creates their directory.
	if !r.config.Exists(profile) {
		return false
	}
	held, err := fsx.Locked(r.claimPath(profile))
	return held || err != nil
}

// Owner returns the PID of the icebath process that runs profile's schedules: this process while it holds the claim, otherwise the
// holder recorded in the held schedule lock when that process runs in this PID namespace.
func (r *Runner) Owner(profile string) (int, bool) {
	if r.Claimed(profile) {
		return os.Getpid(), true
	}
	if !r.Served(profile) {
		return 0, false
	}
	holder := fsx.Holder(r.claimPath(profile))
	if holder == nil {
		return 0, false
	}
	return holder.PID, true
}

// Blocked returns why this process cannot use profile's schedule lock file, so the profile's schedules never run here, or empty when
// nothing stops it.
func (r *Runner) Blocked(profile string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.blocked[profile]
}

// block remembers why the schedule lock file at path could not be used for profile, and logs each new reason once. Caller must hold
// r.mu.
func (r *Runner) block(profile, path string, err error) {
	var (
		foreign *fsx.ForeignLockError
		unsafe  *fsx.UnsafeLockError
	)
	why := err.Error()
	switch {
	case errors.As(err, &foreign), errors.As(err, &unsafe):
	case errors.Is(err, fs.ErrPermission):
		why = "icebath could not open the schedule lock " + path + ", so the scheduled jobs of the " + profile + " profile do not run " +
			"in this process. Check that this account can write to that folder."
	default:
		// A file system without working file locks never proves the profile free, so no process claims it rather than two.
		why = "icebath could not take the schedule lock " + path + ", so the scheduled jobs of the " + profile + " profile do not run " +
			"in this process. Check that the folder is writable and on a disk or network share that supports file locks."
	}
	if r.blocked[profile] == why {
		return
	}
	r.blocked[profile] = why
	log.Warn().Str("profile", profile).Err(err).Msg(why)
}

// Scheduled returns all profiles for which this process currently owns schedules.
func (r *Runner) Scheduled() []string {
	names, err := profile.Names(r.config)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to list profiles for scheduling")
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

// want acquires the handoff request lock for profile to ask the server to release ownership. Caller must hold r.mu.
func (r *Runner) want(profile string) {
	if _, ok := r.wants[profile]; ok {
		return
	}
	if release, ok, err := fsx.TryLock(r.wantPath(profile)); err == nil && ok {
		r.wants[profile] = release
	}
}

// wanted reports whether a terminal process is requesting the schedule lock for profile. Caller must hold r.mu.
func (r *Runner) wanted(profile string) bool {
	held, err := fsx.Locked(r.wantPath(profile))
	return err == nil && held
}

// letGo releases both the schedule lock and any handoff request lock for profile, and forgets why its lock file was unusable, since
// this process no longer tries to take it. Caller must hold r.mu.
func (r *Runner) letGo(profile string) {
	delete(r.blocked, profile)
	if release, ok := r.claims[profile]; ok {
		release()
		delete(r.claims, profile)
		r.reclaimed()
	}
	if release, ok := r.wants[profile]; ok {
		release()
		delete(r.wants, profile)
	}
}

// unclaim temporarily releases and waives the schedule claim for profile before moving or deleting it.
func (r *Runner) unclaim(profile string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.letGo(profile)
	r.waived[profile] = time.Now().Add(waive)
}

// Holds returns an error message if active runs or background tasks in this process prevent renaming or deleting profile.
func (r *Runner) Holds(profile string) string {
	r.mu.Lock()
	running := r.busy[profile] > 0
	for _, run := range r.live {
		if run.Profile == profile {
			r.mu.Unlock()
			return "The profile has active runs. Stop them in Runs, or wait for them to finish."
		}
	}
	registrants := slices.Clone(r.registrants)
	r.mu.Unlock()
	if running {
		return "The profile has active background work, such as a scheduled job script. Wait for it to finish."
	}
	for _, registrant := range registrants {
		if holder, ok := registrant.(interface{ Holds(string) string }); ok {
			if why := holder.Holds(profile); why != "" {
				return why
			}
		}
	}
	return ""
}

// Elsewhere returns a message if another icebath process is running jobs for profile, or empty otherwise.
func (r *Runner) Elsewhere(profile string) string {
	if r.runsElsewhere(profile) {
		return "Another terminal or the server is running jobs for the " + profile + " profile. Stop them in Runs there, or wait for them to " +
			"finish."
	}
	return ""
}

// Stop halts profile runs, background work, and schedule claims before moving the profile directory.
func (r *Runner) Stop(profile string) error {
	return r.halt(profile, "The profile folder moved, so the run was stopped.")
}

// Delete halts profile runs, background work, and schedule claims before deleting the profile.
func (r *Runner) Delete(profile string) error {
	return r.halt(profile, "The profile was deleted, so the run was stopped.")
}

// halt releases schedule claims, stops active runs and scoped work, closes the profile ledger, and notifies Stopper registrants.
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
	// Wait for active runs to write their final state before the profile directory moves or disappears.
	wait := time.NewTimer(scopeWait)
	defer wait.Stop()
	for _, run := range runs {
		select {
		case <-run.over:
			continue
		case <-wait.C:
			log.Warn().Str("profile", profile).Msg("Profile runs timed out during profile move or removal")
		}
		break
	}
	r.unscope(profile)
	// Close the profile ledger handle so the database can move or be deleted cleanly.
	r.unledger(profile)
	return r.stopProfile(profile)
}

// release stops any active runs targeting a deleted session.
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
		// Check the session store for each run's own profile.
		store, err := r.Store(r.Settings(run.Profile))
		if err != nil {
			continue
		}
		if _, err := store.Get(ctx, session); errors.Is(err, sessions.ErrNotFound) {
			run.stop(HaltSession, "The run session was deleted, so the run was stopped.")
		}
	}
}
