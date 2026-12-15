// Package server implements the skill curator for each profile: marking idle skills stale, archiving unused skills, deleting expired
// archives, and merging overlapping skills with a model when enabled. Runs are recorded and reversible via the skill change log.
package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	curatorconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/nickheyer/icebath/v2/internal/power"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	curatorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Source is the runner source name for curator merge passes.
const Source = "curator"

// How often the curator checks if a run is due for each profile.
const tick = 30 * time.Minute

// Maximum model steps for a merge pass.
const mergeSteps = 400

// How often the merge pass polls the skill change log.
const follow = 2 * time.Second

// Timeout for acquiring a profile's curator state lock.
const stateWait = 10 * time.Second

// Timeout for acquiring the per-profile run lock.
const lockWait = time.Second

// Timeout when stopping an active curator run for a profile.
const stopWait = 30 * time.Second

// Maximum number of runs retained in each profile's history.
const kept = 30

// Merge records a skill absorbed into another skill.
type Merge struct {
	From string `json:"from"`
	Into string `json:"into"`
}

// Run records a single curator execution and its actions.
type Run struct {
	ID      string    `json:"id"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
	// Preview reports planned changes without modifying skills.
	Preview bool `json:"preview,omitempty"`
	// Lifecycle transitions applied during the run.
	Stale    []string `json:"stale,omitempty"`
	Revived  []string `json:"revived,omitempty"`
	Archived []string `json:"archived,omitempty"`
	Deleted  []string `json:"deleted,omitempty"`
	// Changes performed by the merge pass.
	Merges  []Merge  `json:"merges,omitempty"`
	Created []string `json:"created,omitempty"`
	Changed []string `json:"changed,omitempty"`
	// Final summary from the merge pass, or empty if it did not run.
	Words string `json:"words,omitempty"`
	// Failure reason if the run or merge pass failed.
	Failure string `json:"failure,omitempty"`
	// Undone indicates all changes from the run were reverted.
	Undone bool `json:"undone,omitempty"`
	// Pre-run snapshot ID, or empty if none was taken.
	Snapshot string `json:"snapshot,omitempty"`
}

// Summary returns a one-line description of the run.
func (r Run) Summary() string {
	verb := func(done, would string) string {
		if r.Preview {
			return would
		}
		return done
	}
	var parts []string
	add := func(n int, done, would string) {
		if n > 0 {
			parts = append(parts, strs.Count(n, "skill")+" "+verb(done, would))
		}
	}
	add(len(r.Stale), "marked stale", "to mark stale")
	add(len(r.Revived), "back in use", "back in use")
	add(len(r.Archived), "archived", "to archive")
	add(len(r.Deleted), "deleted from the archive", "to delete from the archive")
	add(len(r.Merges), "merged", "to merge")
	add(len(r.Created), "made", "to make")
	add(len(r.Changed), "changed", "to change")
	switch {
	case len(parts) > 0:
		return strs.Capital(strings.Join(parts, ", ")) + "."
	case r.Failure != "":
		return strs.Sentence(r.Failure)
	case r.Preview && r.Words != "":
		return "Nothing to mark or archive. The merge pass reported planned merges."
	}
	return "Nothing to clean up."
}

// state stores per-profile curator metadata in <profile>/curator/state.json.
type state struct {
	Paused  bool      `json:"paused,omitempty"`
	LastRun time.Time `json:"last_run,omitzero"`
	Runs    int       `json:"runs,omitempty"`
	// Timestamp when the curator first inspected the profile, starting the initial interval.
	Since time.Time `json:"since,omitzero"`
	// Run history ordered oldest to newest.
	History []Run `json:"history,omitempty"`
	// Temporary merge sessions awaiting spend settlement or transcript cleanup, retried on startup and at the next run.
	Pending []pendingSpend `json:"pending,omitempty"`
}

// pendingSpend is one temporary merge session still to settle: how many of its spend entries are on a ledger already, out of how
// many, so none is recorded twice, and what is left is its deletion once all are.
type pendingSpend struct {
	Session string `json:"session"`
	Done    int    `json:"done,omitempty"`
	Total   int    `json:"total,omitempty"`
}

// clock returns the reference time for scheduling the next run, or zero if never inspected.
func (s state) clock() time.Time {
	if s.LastRun.IsZero() {
		return s.Since
	}
	return s.LastRun
}

// Event represents a progress line or status update emitted during a run.
type Event struct {
	Line, Status string
	// Display tone for the line; defaults to plain when unspecified.
	Tone curatorv1.Tone
}

var (
	ErrRunning = errors.New("The curator is already running for this profile.")
	ErrIdle    = errors.New("The curator is not running for this profile.")
	ErrNoRun   = errors.New("That run is no longer in the history.")
	// Reasons a run stopped early: user cancellation or profile relocation/deletion.
	errStopped = errors.New("You stopped the curator.")
	errMoved   = errors.New("The profile folder was moved or deleted, so the curator stopped.")
	// Returned when the profile no longer exists to prevent recreating its folder.
	errGone = errors.New("The profile no longer exists, so curator work was not saved.")
)

// Curator manages skill maintenance across profiles, dispatching merge passes via the runner host.
type Curator struct {
	config    *config.Config
	skills    *skills.Registry
	runner    *runner.Registry
	sessions  *sessions.Registry
	tools     *tools.Registry
	providers *provider.Registry

	mu sync.Mutex
	// Active runs in this process, keyed by profile.
	going map[string]*going
}

// going tracks an active run's cancellation function and completion signal.
type going struct {
	stop func(cause error)
	done chan struct{}
}

func (*Curator) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Skill curator"}}
}

// Service returns the runner service descriptor for the curator.
func (c *Curator) Service() runner.Service {
	return runner.Service{Name: "curator", Title: "Curator", About: "Cleans up skills in scheduled profiles when a run is due",
		Claims: true}
}

// Start periodically checks scheduled profiles and begins due curator runs.
func (c *Curator) Start(ctx context.Context, host *runner.Runner) error {
	return runner.Every(ctx, func() time.Duration { return tick }, func(ctx context.Context) error {
		names, err := profile.Names(c.config)
		if err != nil {
			log.Debug().Err(err).Msg("curator: failed to list profiles")
			return nil
		}
		now := time.Now()
		for _, name := range names {
			// Skip profiles not scheduled by this host without creating folders.
			if !host.Starts(name) {
				continue
			}
			cfg, err := c.config.Of(name)
			if err != nil {
				continue
			}
			// Settle leftover merge sessions under the run lock even when no pass is due, avoiding concurrent double-settlement.
			if len(c.read(cfg).Pending) > 0 {
				if release, err := c.hold(cfg); err == nil {
					c.settleSpend(ctx, cfg)
					release()
				}
			}
			if !c.due(ctx, cfg, now) {
				continue
			}
			if err := c.Begin(cfg, false, nil, nil); err != nil && !errors.Is(err, ErrRunning) {
				log.Warn().Str("profile", name).Err(err).Msg("curator run failed to start")
			}
		}
		return nil
	})
}

// Stop cancels any active run for the named profile and waits for it to exit before profile changes proceed.
func (c *Curator) Stop(name string) error {
	c.mu.Lock()
	g := c.going[name]
	c.mu.Unlock()
	if g == nil {
		return nil
	}
	g.stop(errMoved)
	select {
	case <-g.done:
		return nil
	case <-time.After(stopWait):
		return errors.New("The curator run for this profile did not stop in time.")
	}
}

// Holds returns a reason if an active curator run blocks moving or deleting the profile.
func (c *Curator) Holds(name string) string {
	cfg, err := c.config.Of(name)
	if err != nil || !c.running(cfg) {
		return ""
	}
	return "The curator is updating this profile's skills. Stop it in Curator or wait for it to finish."
}

func (c *Curator) scope(cfg *config.Config) *skills.Scope { return c.skills.Scope(cfg, "") }

func folder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "curator")
}

func statePath(cfg *config.Config) string { return filepath.Join(folder(cfg), "state.json") }

// runLock returns the per-profile lock file path acquired for the duration of a run.
func runLock(cfg *config.Config) string { return filepath.Join(folder(cfg), "run.lock") }

func (c *Curator) read(cfg *config.Config) state {
	var st state
	if data, err := os.ReadFile(statePath(cfg)); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

// change updates and persists the profile's curator state under a file lock, skipping deleted profiles.
func (c *Curator) change(cfg *config.Config, fn func(st *state)) error {
	if !cfg.Exists(cfg.Profile()) {
		return errGone
	}
	file := statePath(cfg)
	release, err := fsx.Lock(context.Background(), file+".lock", stateWait)
	if err != nil {
		return err
	}
	defer release()
	st := c.read(cfg)
	fn(&st)
	if len(st.History) > kept {
		st.History = slices.Clone(st.History[len(st.History)-kept:])
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(file, data, 0o600)
}

// running reports whether a curator run is active for the profile in this or another process.
func (c *Curator) running(cfg *config.Config) bool {
	c.mu.Lock()
	_, own := c.going[cfg.Profile()]
	c.mu.Unlock()
	if own {
		return true
	}
	// Avoid creating a lock file if no run has acquired a lock.
	lock := runLock(cfg)
	if !fsx.IsFile(lock) {
		return false
	}
	release, free, err := fsx.TryLock(lock)
	if err != nil {
		return false
	}
	if free {
		release()
	}
	return !free
}

// hold acquires the per-profile run lock, returning ErrRunning if a run is already active.
func (c *Curator) hold(cfg *config.Config) (func(), error) {
	c.mu.Lock()
	_, own := c.going[cfg.Profile()]
	c.mu.Unlock()
	if own {
		return nil, ErrRunning
	}
	release, err := fsx.Lock(context.Background(), runLock(cfg), lockWait)
	if _, held := errors.AsType[*fsx.TimeoutError](err); held {
		return nil, ErrRunning
	}
	if err != nil {
		return nil, fmt.Errorf("could not acquire curator lock in profile folder: %w", err)
	}
	return release, nil
}

// Pause pauses or resumes automatic curator runs for the profile.
func (c *Curator) Pause(cfg *config.Config, paused bool) error {
	return c.change(cfg, func(st *state) { st.Paused = paused })
}

// due reports whether an automatic run should start for the profile: enabled, not paused or running, past interval and idle delay
// (excluding scheduled and curator sessions), and permitted by power policy.
func (c *Curator) due(ctx context.Context, cfg *config.Config, now time.Time) bool {
	if !cfg.GetBool(curatorconfig.Enabled) {
		return false
	}
	st := c.read(cfg)
	if st.Paused || c.running(cfg) {
		return false
	}
	// Record the initial inspection time without running so new profiles wait one full interval.
	if st.clock().IsZero() {
		if err := c.change(cfg, func(fresh *state) {
			if fresh.clock().IsZero() {
				fresh.Since = now
			}
		}); err != nil {
			log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("curator: failed to record initial inspection time")
		}
		return false
	}
	if now.Sub(st.clock()) < cfg.GetDuration(curatorconfig.Every) {
		return false
	}
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return false
	}
	var started []string
	for _, source := range c.runner.Host().Sources() {
		started = append(started, source.Name)
	}
	recent, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Profile: cfg.Profile(), Limit: 1, ExcludeSources: started,
		IncludeArchived: true, IncludeHidden: true, IncludeChildren: true})
	if err != nil {
		return false
	}
	if len(recent) > 0 && now.Sub(recent[0].GetUpdated().AsTime()) < cfg.GetDuration(curatorconfig.Idle) {
		return false
	}
	// Skip maintenance if running on battery when upkeep is restricted.
	return !power.Held(cfg, power.Upkeep, "The curator run for "+cfg.Profile())
}

// Begin starts a curator run (or preview) for the profile in the background. emit receives progress events; ended is called on completion
// and returns true if handled. Unhandled completions notify the user.
func (c *Curator) Begin(cfg *config.Config, preview bool, emit func(Event), ended func(Run, error) bool) error {
	cfg, err := cfg.Of(cfg.Profile())
	if err != nil {
		return err
	}
	host := c.runner.Host()
	name := cfg.Profile()
	if host != nil {
		if why := host.Held(name); why != "" {
			return errors.New(why)
		}
	}
	release, err := c.hold(cfg)
	if err != nil {
		return err
	}
	if emit == nil {
		emit = func(Event) {}
	}
	ctx, stop := context.WithCancelCause(host.Context())
	g := &going{stop: stop, done: make(chan struct{})}
	c.mu.Lock()
	if c.going == nil {
		c.going = map[string]*going{}
	}
	c.going[name] = g
	c.mu.Unlock()
	if why := host.Held(name); why != "" {
		c.mu.Lock()
		if c.going[name] == g {
			delete(c.going, name)
		}
		c.mu.Unlock()
		stop(nil)
		release()
		close(g.done)
		return errors.New(why)
	}
	host.Go(name, func(context.Context) {
		watchDone := make(chan struct{})
		go func() {
			for {
				shifted := host.Shifted()
				if why := host.Held(name); why != "" {
					stop(errors.New(why))
					return
				}
				select {
				case <-watchDone:
					return
				case <-ctx.Done():
					return
				case <-shifted:
				}
			}
		}()
		run, err := c.run(ctx, cfg, preview, emit)
		close(watchDone)
		// Skip notifications for runs stopped by icebath, the user, or a profile move.
		interrupted := ctx.Err() != nil
		c.mu.Lock()
		if c.going[name] == g {
			delete(c.going, name)
		}
		c.mu.Unlock()
		stop(nil)
		release()
		close(g.done)
		if ended != nil && ended(run, err) {
			return
		}
		if !interrupted {
			c.tell(cfg, run)
		}
	})
	return nil
}

// tell notifies the user about an unattended run that modified skills or failed.
func (c *Curator) tell(cfg *config.Config, run Run) {
	done := run.done()
	switch {
	case run.Preview || done == 0 && run.Failure == "":
		return
	case done == 0:
		c.runner.Host().Tell(cfg, "The curator ran while you were away and encountered an error. "+strs.Full(run.Failure))
	default:
		text := "The curator cleaned up your skills while you were away. " + run.Summary()
		if run.Failure != "" {
			text += " " + strs.Full(run.Failure)
		}
		text += " Check Runs in /curator to see what changed"
		if cfg.GetBool(skillsconfig.Ledger) {
			text += " or revert changes"
		}
		c.runner.Host().Tell(cfg, text+".")
	}
}

// HaltPaused cancels active curator runs matching profile (or all profiles when profile is empty) due to emergency stop.
func (c *Curator) HaltPaused(profile, why string) int {
	cause := errors.New(cmp.Or(strings.TrimSpace(why), "Profile is paused."))
	c.mu.Lock()
	var targets []*going
	for name, g := range c.going {
		if profile == "" || name == profile {
			targets = append(targets, g)
		}
	}
	c.mu.Unlock()
	for _, g := range targets {
		g.stop(cause)
	}
	return len(targets)
}

// Halt stops an active run in this process or cancels a remote merge pass, returning a status message or ErrIdle.
func (c *Curator) Halt(cfg *config.Config) (string, error) {
	name := cfg.Profile()
	c.mu.Lock()
	g := c.going[name]
	c.mu.Unlock()
	if g != nil {
		g.stop(errStopped)
		return "The curator is stopping. Changes made so far are saved in Runs.", nil
	}
	host := c.runner.Host()
	asked := 0
	for _, record := range host.Live(name) {
		if record.Source == Source {
			asked += host.CancelOf(name, Source, record.Origin, errStopped.Error())
		}
	}
	switch {
	case asked > 0:
		return "The curator is stopping in the process running it. Changes made so far are saved in Runs.", nil
	case c.running(cfg):
		return "", errors.New("Another icebath process is currently checking the profile's skills.")
	}
	return "", ErrIdle
}

// stopped returns a user-facing cancellation reason for ctx.
func stopped(ctx context.Context) string {
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause.Error()
	}
	return "icebath stopped, so the curator stopped."
}

// run executes a full curator pass under the run lock: optional snapshot, lifecycle transitions, optional merge pass, and history
// persistence.
func (c *Curator) run(ctx context.Context, cfg *config.Config, preview bool, emit func(Event)) (Run, error) {
	// Settle any pending temporary merge sessions left over from an earlier pass first.
	c.settleSpend(context.WithoutCancel(ctx), cfg)
	scope := c.scope(cfg)
	run := Run{ID: strs.Random(6), Started: time.Now().UTC(), Preview: preview}
	if host := c.runner.Host(); host != nil {
		if why := host.Held(cfg.Profile()); why != "" {
			run.Failure = why
			run.Ended = time.Now().UTC()
			return run, nil
		}
	}
	if c.before(cfg, scope, &run, emit) {
		emit(Event{Status: "Checking skill usage..."})
		needed := c.needs(ctx, cfg, scope)
		switch err := c.transitions(ctx, cfg, scope, needed, &run, emit); {
		case ctx.Err() != nil:
			run.Failure = stopped(ctx)
		case err != nil:
			run.Failure = "Failed to read skills. " + strs.Sentence(err.Error())
		}
		if run.Failure == "" {
			if host := c.runner.Host(); host != nil {
				if why := host.Held(cfg.Profile()); why != "" {
					run.Failure = why
				}
			}
		}
		if run.Failure == "" && cfg.GetBool(curatorconfig.Consolidate) {
			if candidates := c.candidates(scope, needed); len(candidates) > 1 {
				c.merge(ctx, cfg, scope, &run, candidates, emit)
			} else {
				emit(Event{Line: "Fewer than two merge candidates found. Skipping the merge pass."})
			}
		}
	} else {
		emit(Event{Line: run.Failure, Tone: curatorv1.Tone_TONE_BAD})
	}
	c.settle(cfg, scope, &run)
	run.Ended = time.Now().UTC()
	err := c.change(cfg, func(st *state) {
		if !preview {
			st.LastRun, st.Runs = run.Started, st.Runs+1
		}
		st.History = append(st.History, run)
	})
	return run, err
}

// needs tracks skill names (full and basename, lowercased) referenced by prompts, bundles, auto-load settings, or scheduled jobs so the
// curator skips them.
type needs map[string]bool

func (n needs) of(entry skills.Entry) bool {
	return n[strings.ToLower(entry.Name)] || entry.Load != "" && n[strings.ToLower(entry.Load)]
}

func (c *Curator) needs(ctx context.Context, cfg *config.Config, scope *skills.Scope) needs {
	out := needs{}
	add := func(refs ...string) {
		for _, ref := range refs {
			if ref = strings.ToLower(strings.TrimSpace(ref)); ref != "" {
				out[ref], out[path.Base(ref)] = true, true
			}
		}
	}
	for name := range skills.Essential {
		add(name)
	}
	add(cfg.GetStringSlice(skillsconfig.AutoLoad)...)
	if bundles, err := scope.Bundles(); err == nil {
		for _, bundle := range bundles {
			add(bundle.Skills...)
		}
	}
	if scheduler, err := c.runner.Host().Scheduler(); err == nil {
		jobs, err := scheduler.Jobs(ctx, cfg)
		if err != nil {
			log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("curator: failed to read scheduled jobs")
		}
		for _, job := range jobs {
			add(job.Skills...)
		}
	}
	return out
}

// tends reports whether the curator manages a skill (agent-created, user-adopted, or bundled) and whether it is bundled.
func tends(origins *skills.Origins, name, dir string, record *skills.Record) (tended, bundled bool) {
	if ok, err := origins.Eligible(name, dir); err != nil || !ok {
		return false, false
	}
	bundled, err := origins.Bundled(name)
	if err != nil {
		return false, false
	}
	return bundled || record.Managed(), bundled
}

// present returns each unique loadable skill entry for the profile.
func present(scope *skills.Scope) []skills.Entry {
	seen := map[string]bool{}
	var out []skills.Entry
	for _, entry := range scope.Loadable(true) {
		if !seen[entry.Name] {
			seen[entry.Name] = true
			out = append(out, entry)
		}
	}
	return out
}

// transitions marks idle skills stale, archives expired skills, revives recently used stale skills, and purges expired archives, skipping
// pinned, locked, and referenced skills.
func (c *Curator) transitions(ctx context.Context, cfg *config.Config, scope *skills.Scope, needed needs, run *Run, emit func(Event)) error {
	usage, err := scope.Usage()
	if err != nil {
		return err
	}
	ctx = skills.As(ctx, skills.ActorCurator)
	would := func(done, preview string) string {
		if run.Preview {
			return preview
		}
		return done
	}
	warn := func(text string, err error) {
		emit(Event{Line: text + " " + strs.Sentence(err.Error()), Tone: curatorv1.Tone_TONE_WARN})
	}
	staleAfter, archiveAfter := cfg.GetDuration(curatorconfig.StaleAfter), cfg.GetDuration(curatorconfig.ArchiveAfter)
	entries := present(scope)
	slices.SortFunc(entries, func(a, b skills.Entry) int { return cmp.Compare(a.Name, b.Name) })
	// Refresh origins after each archive since moving folders alters the suppression list.
	origins := scope.Origins()
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if host := c.runner.Host(); host != nil {
			if why := host.Held(cfg.Profile()); why != "" {
				return errors.New(why)
			}
		}
		name, record := entry.Name, usage[entry.Name]
		if needed.of(entry) {
			continue
		}
		tended, bundled := tends(origins, name, entry.Dir(), record)
		if !tended {
			continue
		}
		if record == nil {
			if !run.Preview {
				if err := origins.Seen(ctx, name); err != nil {
					warn("The stale timer for "+name+" did not start.", err)
				}
			}
			continue
		}
		if record.Pinned || record.Locked || record.State == skills.StateArchived {
			continue
		}
		// Unseen bundled skills with no activity start their stale timer now rather than using record creation time.
		if bundled && record.UseCount == 0 && record.Activity() == "" && record.FirstSeenAt == "" {
			if !run.Preview {
				if err := scope.Reanchor(ctx, name); err != nil {
					warn("The stale timer for "+name+" did not start.", err)
				}
			}
			continue
		}
		idle := time.Since(since(record))
		days := strs.Rounded(idle)
		switch {
		case archiveAfter > 0 && idle >= archiveAfter:
			if !run.Preview {
				_, err := scope.Archive(ctx, name)
				origins = scope.Origins()
				if err != nil {
					warn(name+" could not be archived.", err)
					continue
				}
			}
			run.Archived = append(run.Archived, name)
			emit(Event{Line: would("Archived ", "Would archive ") + name + ", unused for " + days + "."})
		case staleAfter > 0 && idle >= staleAfter && record.State != skills.StateStale:
			if !run.Preview {
				if err := origins.SetState(ctx, name, skills.StateStale); err != nil {
					warn(name+" could not be marked stale.", err)
					continue
				}
			}
			run.Stale = append(run.Stale, name)
			emit(Event{Line: would("Marked ", "Would mark ") + name + " stale, unused for " + days + "."})
		case idle < staleAfter && record.State == skills.StateStale:
			if !run.Preview {
				if err := origins.SetState(ctx, name, skills.StateActive); err != nil {
					warn(name+" could not be made active again.", err)
					continue
				}
			}
			run.Revived = append(run.Revived, name)
			emit(Event{Line: name + " is active again."})
		}
	}
	ttl := cfg.GetDuration(curatorconfig.ArchiveTTL)
	if ttl <= 0 {
		return nil
	}
	names, err := expired(scope, ttl)
	if err != nil {
		return err
	}
	for _, name := range names {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if host := c.runner.Host(); host != nil {
			if why := host.Held(cfg.Profile()); why != "" {
				return errors.New(why)
			}
		}
		if !run.Preview {
			if err := scope.Purge(ctx, name); err != nil {
				warn(name+" could not be deleted from the archive.", err)
				continue
			}
		}
		run.Deleted = append(run.Deleted, name)
		emit(Event{Line: would("Deleted ", "Would delete ") + name + " from the archive."})
	}
	return nil
}

// since returns the last activity timestamp for a skill, falling back to first-seen or creation time.
func since(record *skills.Record) time.Time {
	for _, stamp := range []string{record.Activity(), record.FirstSeenAt, record.CreatedAt} {
		if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
			return at
		}
	}
	return time.Now()
}

// candidates formats eligible skills for the merge pass, excluding bundled, disabled, pinned, locked, archived, and referenced skills.
func (c *Curator) candidates(scope *skills.Scope, needed needs) []string {
	usage, err := scope.Usage()
	if err != nil {
		return nil
	}
	disabled := scope.Disabled()
	origins := scope.Origins()
	var lines []string
	for _, entry := range present(scope) {
		record := usage[entry.Name]
		if record == nil || record.Pinned || record.Locked || record.State == skills.StateArchived || disabled[entry.Name] || needed.of(entry) {
			continue
		}
		if tended, bundled := tends(origins, entry.Name, entry.Dir(), record); !tended || bundled {
			continue
		}
		last := "never"
		if at, err := time.Parse(time.RFC3339Nano, record.Activity()); err == nil {
			last = at.Format(time.DateOnly)
		}
		lines = append(lines, fmt.Sprintf("- %s (%s): used %s, viewed %d, patched %d, last active %s. %s", entry.Name,
			cmp.Or(record.State, skills.StateActive), strs.Count(int(record.UseCount), "time"), record.ViewCount, record.PatchCount, last,
			strs.Line(entry.Description)))
	}
	slices.Sort(lines)
	return lines
}

// route stores the provider, model, reasoning effort, and speed configured for the merge pass.
type route struct {
	provider, model, effort, speed string
}

// route resolves the model configuration for the merge pass and returns a warning if the configured helper provider is missing.
func (c *Curator) route(cfg *config.Config) (route, string) {
	held := auxiliary.Held(cfg, c.providers, curatorconfig.Task)
	if held.Missing != "" {
		return route{effort: held.Effort, speed: held.Speed}, "The curator's helper model is set to " + held.Missing + ", which is " +
			"unavailable in this profile, so the merge pass will use the profile's default model."
	}
	return route{provider: held.Provider, model: held.Model, effort: held.Effort, speed: held.Speed}, ""
}

// merge dispatches the merge pass to the runner host in a hidden, temporary session with restricted skill tools and streams logged changes.
func (c *Curator) merge(ctx context.Context, cfg *config.Config, scope *skills.Scope, run *Run, candidates []string, emit func(Event)) {
	host := c.runner.Host()
	on, note := c.route(cfg)
	if note != "" {
		emit(Event{Line: note, Tone: curatorv1.Tone_TONE_WARN})
	}
	rules := mergePrompt(skills.IndexWidth(cfg))
	text := rules + "\n\n" + mergeEnd
	allowed := slices.Clone(skills.Tools)
	if run.Preview {
		text = previewPrompt + "\n\n" + rules + "\n\n" + previewEnd
		allowed = slices.DeleteFunc(allowed, func(name string) bool { return name == skills.ManageTool })
	}
	text += "\n\nSkills you may merge or archive, with usage details:\n" + strings.Join(candidates, "\n")
	disabled := cfg.GetStringSlice(toolsconfig.Disabled)
	for _, def := range c.tools.Tools() {
		if !slices.Contains(allowed, def.Name) && !slices.Contains(disabled, def.Name) {
			disabled = append(disabled, def.Name)
		}
	}
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Origin: run.ID, Title: "Skill curator", Text: text,
		Display: "Merging overlapping skills", Provider: on.provider, Model: on.model, Effort: on.effort, Speed: on.speed,
		Settings: map[string]any{toolsconfig.Disabled: disabled}, Unattended: true, Hidden: true, Steps: mergeSteps,
		Scope: func(ctx context.Context) context.Context { return skills.As(skills.Review(ctx), skills.ActorCurator) }}
	began := time.Now()
	ended := make(chan *runner.Run, 1)
	emit(Event{Status: "Merging overlapping skills..."})
	_, err := host.Dispatch(ctx, request, func(finished *runner.Run) { ended <- finished })
	if err != nil {
		run.Failure = "Failed to start merge pass. " + strs.Sentence(err.Error())
		emit(Event{Line: run.Failure, Tone: curatorv1.Tone_TONE_BAD})
		return
	}
	seen := map[string]bool{}
	ticker := time.NewTicker(follow)
	defer ticker.Stop()
	stopping := ctx.Done()
	for {
		select {
		case finished := <-ended:
			c.collect(scope, began, run, seen, emit)
			reply := finished.Reply
			run.Words = strings.TrimSpace(reply.Text)
			if reply.Failure != "" {
				run.Failure = "The merge pass did not finish. " + strs.Sentence(reply.Failure)
				emit(Event{Line: run.Failure, Tone: curatorv1.Tone_TONE_WARN})
			}
			if session := cmp.Or(reply.Session, finished.Current()); session != "" {
				// The session is written down before anything is done with it, so a pass cut short here is settled by the next one.
				if err := c.change(cfg, func(st *state) {
					if !slices.ContainsFunc(st.Pending, func(p pendingSpend) bool { return p.Session == session }) {
						st.Pending = append(st.Pending, pendingSpend{Session: session})
					}
				}); err != nil {
					log.Warn().Str("profile", cfg.Profile()).Str("session", session).Err(err).
						Msg("Failed to record the temporary merge session, so its transcript stays until it is deleted by hand")
				}
				c.settleSpend(context.WithoutCancel(ctx), cfg)
			}
			return
		case <-stopping:
			stopping = nil
			host.CancelOf(cfg.Profile(), Source, run.ID, stopped(ctx))
		case <-ticker.C:
			c.collect(scope, began, run, seen, emit)
			emit(Event{Status: "Merging overlapping skills, " + strs.Rounded(time.Since(began)) + " elapsed..."})
		}
	}
}

// settleSpend records spend from pending temporary merge sessions onto the daily ledger and deletes their transcripts so neither
// cost nor skill content leaks after failures. Unfinished items retain progress and retry at startup and on the next run.
func (c *Curator) settleSpend(ctx context.Context, cfg *config.Config) {
	pending := c.read(cfg).Pending
	if len(pending) == 0 {
		return
	}
	store, err := c.sessions.Of(cfg)
	if err != nil {
		log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("curator: no session store to settle temporary merge sessions")
		return
	}
	var left []pendingSpend
	for _, p := range pending {
		if p.Total == 0 || p.Done < p.Total {
			done, total, err := mergeSpend(ctx, store, cfg.Profile(), p.Session, p.Done, time.Now())
			p.Done, p.Total = done, total
			if err != nil {
				log.Warn().Str("profile", cfg.Profile()).Str("session", p.Session).Err(err).
					Msg("Failed to record curator merge spend, will retry on the next run")
				left = append(left, p)
				continue
			}
		}
		if _, err := store.Delete(ctx, p.Session); err != nil && !errors.Is(err, sessions.ErrNotFound) {
			log.Warn().Str("profile", cfg.Profile()).Str("session", p.Session).Err(err).
				Msg("Failed to delete temporary curator merge session, will retry on the next run")
			left = append(left, p)
		}
	}
	if err := c.change(cfg, func(st *state) {
		// Sessions recorded while this ran stay.
		st.Pending = slices.DeleteFunc(st.Pending, func(now pendingSpend) bool {
			return slices.ContainsFunc(pending, func(was pendingSpend) bool { return was.Session == now.Session })
		})
		st.Pending = append(left, st.Pending...)
	}); err != nil && !errors.Is(err, errGone) {
		log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("curator: failed to save the temporary merge sessions left to settle")
	}
}

// mergeSpend records model and auxiliary usage from fork and its lineage (starting at index from) onto the curator's daily
// ledger (sessions.Ledger), returning recorded and total entry counts (both zero if the session is gone).
func mergeSpend(ctx context.Context, store sessions.Store, profileName, fork string, from int, now time.Time) (done, total int, err error) {
	chain, err := store.Lineage(ctx, fork)
	if err != nil || len(chain) == 0 {
		chain = []string{fork}
	}
	var entries []sessions.Spend
	for _, seg := range chain {
		segSession, err := store.Get(ctx, seg)
		if err != nil {
			if errors.Is(err, sessions.ErrNotFound) {
				continue
			}
			return from, 0, err
		}
		rows, err := store.Usages(ctx, []string{seg})
		if err != nil {
			return from, 0, err
		}
		var counted insights.Usage
		for _, row := range rows {
			if curatorOwnRow(row) {
				counted = curatorSumUsage(counted, row.Usage)
			}
			task := curatorconfig.Task
			if sub := strings.ToLower(strings.TrimSpace(row.Task)); sub != "" && sub != curatorconfig.Task {
				task = "curator_" + strings.TrimPrefix(sub, "curator_")
			}
			for _, call := range curatorCarryRow(row, profileName) {
				entries = append(entries, sessions.Spend{Task: task, Call: call})
			}
		}
		usage := segSession.GetUsage()
		rest := sessions.AuxiliaryCall{Model: segSession.GetModel(), Provider: segSession.GetProvider(), BaseURL: segSession.GetBaseUrl(),
			Tokens: sessions.TokenCounts{Input: max(usage.GetInput()-counted.Input, 0), Output: max(usage.GetOutput()-counted.Output, 0),
				CacheRead: max(usage.GetCacheRead()-counted.CacheRead, 0), CacheWrite: max(usage.GetCacheWrite()-counted.CacheWrite, 0),
				Reasoning: max(usage.GetReasoning()-counted.Reasoning, 0)},
			Calls: max(usage.GetApiCalls()-counted.Calls, 0), Estimated: curatorBeyond(usage.GetEstimatedCost(), counted.Cost),
			Actual: curatorBeyond(usage.GetActualCost(), counted.Actual), CostStatus: usage.GetCostStatus(), CostSource: usage.GetCostSource(),
			Profile: profileName}
		if rest.Calls > 0 || rest.Tokens.Any() || rest.Estimated != 0 || rest.Actual != 0 {
			entries = append(entries, sessions.Spend{Task: curatorconfig.Task, Call: rest})
		}
	}
	done, err = sessions.Attribute(ctx, store, entries, from, func(bool) (string, error) {
		return sessions.Ledger(ctx, store, profileName, Source, "Skill curator", sessions.LedgerCurator, now)
	})
	return done, len(entries), err
}

func curatorOwnRow(row insights.Row) bool {
	return row.Task == "" || row.Task == speechconfig.VoiceChat || row.Calls == 0 && row.Tokens() == 0 && row.Reasoning == 0
}

func curatorCarryRow(row insights.Row, profileName string) []sessions.AuxiliaryCall {
	route := sessions.AuxiliaryCall{Model: row.Model, Provider: row.Provider, BaseURL: row.BaseURL, Profile: profileName}
	unpriced := min(row.Unpriced, row.Calls)
	included := min(row.Included, row.Calls-unpriced)
	var out []sessions.AuxiliaryCall
	for _, part := range []struct {
		calls  int64
		status string
	}{{unpriced, insights.Unpriced}, {included, insights.Included}} {
		if part.calls > 0 {
			split := route
			split.Calls, split.CostStatus = part.calls, part.status
			out = append(out, split)
		}
	}
	whole := route
	whole.Tokens = sessions.TokenCounts{Input: row.Input, Output: row.Output, CacheRead: row.CacheRead, CacheWrite: row.CacheWrite,
		Reasoning: row.Reasoning}
	whole.Calls, whole.Estimated, whole.Actual, whole.CostSource = row.Calls-unpriced-included, row.Cost, row.Actual, row.CostSource
	switch {
	case whole.Calls > 0 && row.CostStatus != "" && row.CostStatus != insights.Unpriced && row.CostStatus != insights.Included:
		whole.CostStatus = row.CostStatus
	case whole.Calls > 0:
		whole.CostStatus = insights.Estimated
	case row.Calls > 0:
	case row.Unpriced > 0:
		whole.CostStatus = insights.Unpriced
	case row.Included > 0:
		whole.CostStatus = insights.Included
	case row.CostStatus != "":
		whole.CostStatus = row.CostStatus
	}
	if whole.Calls > 0 || whole.Tokens.Any() || whole.Estimated != 0 || whole.Actual != 0 {
		out = append(out, whole)
	}
	return out
}

func curatorSumUsage(a, b insights.Usage) insights.Usage {
	return insights.Usage{Calls: a.Calls + b.Calls, Input: a.Input + b.Input, Output: a.Output + b.Output,
		CacheRead: a.CacheRead + b.CacheRead, CacheWrite: a.CacheWrite + b.CacheWrite, Reasoning: a.Reasoning + b.Reasoning,
		Cost: a.Cost + b.Cost, Actual: a.Actual + b.Actual, Unpriced: a.Unpriced + b.Unpriced, Included: a.Included + b.Included}
}

func curatorBeyond(total, rows float64) float64 {
	if rest := total - rows; rest > 1e-12 {
		return rest
	}
	return 0
}

// collect scans the skill change log for curator actions since began and emits events for new entries.
func (c *Curator) collect(scope *skills.Scope, began time.Time, run *Run, seen map[string]bool, emit func(Event)) {
	entries, err := scope.Entries("", -1)
	if err != nil {
		return
	}
	for _, entry := range slices.Backward(entries) {
		at, err := time.Parse(time.RFC3339Nano, entry.TS)
		if err != nil || at.Before(began) || entry.Actor != skills.ActorCurator || seen[entry.ID] {
			continue
		}
		seen[entry.ID] = true
		switch entry.Action {
		case "delete":
			into, _ := entry.Evidence["absorbed_into"].(string)
			if into == "" {
				continue
			}
			run.Merges = append(run.Merges, Merge{From: entry.Skill, Into: into})
			emit(Event{Line: "Merged " + entry.Skill + " into " + into + ".", Tone: curatorv1.Tone_TONE_GOOD})
		case "create":
			run.Created = append(run.Created, entry.Skill)
			emit(Event{Line: "Created " + entry.Skill + "."})
		case "patch", "edit", "write_file", "remove_file":
			if !slices.Contains(run.Changed, entry.Skill) {
				run.Changed = append(run.Changed, entry.Skill)
				emit(Event{Line: "Changed " + entry.Skill + "."})
			}
		}
	}
}

// State returns the current curator status and run history (newest first) for the profile.
func (c *Curator) State(cfg *config.Config) (paused, running bool, last time.Time, runs int, history []Run) {
	st := c.read(cfg)
	history = slices.Clone(st.History)
	slices.Reverse(history)
	return st.Paused, c.running(cfg), st.LastRun, st.Runs, history
}

// Next returns when the next automatic run is due (one interval after the last run or initial inspection), or zero before inspection.
func (c *Curator) Next(cfg *config.Config) time.Time {
	start := c.read(cfg).clock()
	if start.IsZero() {
		return time.Time{}
	}
	return start.Add(cfg.GetDuration(curatorconfig.Every))
}

// Undo reverts every change made by the specified run through the skill change log, recording each revert as a user action.
func (c *Curator) Undo(ctx context.Context, cfg *config.Config, id string) (string, error) {
	release, err := c.hold(cfg)
	if err != nil {
		return "", err
	}
	defer release()
	st := c.read(cfg)
	at := slices.IndexFunc(st.History, func(r Run) bool { return r.ID == id })
	if at < 0 {
		return "", ErrNoRun
	}
	run := st.History[at]
	switch {
	case run.Preview:
		return "", errors.New("A preview run makes no changes to undo.")
	case run.Undone:
		return "", errors.New("That run was already undone.")
	case !cfg.GetBool(skillsconfig.Ledger):
		return "", errors.New("Skill change history is disabled, so this run cannot be undone. Enable History in Skills settings.")
	}
	scope := c.scope(cfg)
	entries, err := scope.Entries("", -1)
	if err != nil {
		return "", err
	}
	ctx = skills.As(ctx, skills.ActorUser)
	restored, failed := 0, []string{}
	for _, entry := range entries {
		when, err := time.Parse(time.RFC3339Nano, entry.TS)
		if err != nil || entry.Actor != skills.ActorCurator || when.Before(run.Started) || when.After(run.Ended) {
			continue
		}
		switch entry.Action {
		case "archive", "delete":
			archived, _ := scope.Archived()
			if !slices.Contains(archived, entry.Skill) {
				continue
			}
			if _, err := scope.Restore(ctx, entry.Skill); err != nil {
				failed = append(failed, entry.Skill)
				continue
			}
		case "purge", "create", "patch", "edit", "write_file", "remove_file":
			if _, err := scope.Rollback(ctx, entry.ID); err != nil {
				failed = append(failed, entry.Skill)
				continue
			}
		default:
			continue
		}
		restored++
	}
	for _, name := range run.Stale {
		if record, err := scope.Record(name); err == nil && record.State == skills.StateStale {
			if scope.SetState(ctx, name, skills.StateActive) == nil {
				restored++
			}
		}
	}
	for _, name := range run.Revived {
		if record, err := scope.Record(name); err == nil && record.State == skills.StateActive {
			if scope.SetState(ctx, name, skills.StateStale) == nil {
				restored++
			}
		}
	}
	if err := c.change(cfg, func(st *state) {
		for i := range st.History {
			if st.History[i].ID == id {
				st.History[i].Undone = true
			}
		}
	}); err != nil {
		return "", err
	}
	message := "Reverted " + strs.Count(restored, "change") + " from the run."
	if len(failed) > 0 {
		message += " Could not revert: " + strs.And(strs.Unique(failed)) + "."
	}
	return message, nil
}
