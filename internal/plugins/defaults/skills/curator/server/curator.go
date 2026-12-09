// The skill curator of every profile: idle skills marked stale and archived, old archived ones deleted, and skills that overlap merged by a
// model when the profile lets it. Each run is kept with what it did, and the change log of the skills puts it back when asked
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
	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	curatorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Source of the runs of the merge pass
const Source = "curator"

// How often the curator looks whether a run is due for each profile this icebath schedules
const tick = 30 * time.Minute

// Most model calls of the merge pass, which works through every cluster of skills
const mergeSteps = 400

// How often the merge pass is looked at for the changes it made
const follow = 2 * time.Second

// Longest a change of a profile's curator state waits for another process holding it
const stateWait = 10 * time.Second

// Longest the start of a run or an undo waits for a look at whether a run goes on to let go of the run lock
const lockWait = time.Second

// Longest a stop of a profile waits for its run going on in this icebath to end
const stopWait = 30 * time.Second

// Runs kept in each profile's history
const kept = 30

// A skill merged into another
type Merge struct {
	From string `json:"from"`
	Into string `json:"into"`
}

// One run of the curator and what it did
type Run struct {
	ID      string    `json:"id"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
	// Said what it would do, changing nothing
	Preview bool `json:"preview,omitempty"`
	// Skills marked stale, used again, archived and deleted from the archive
	Stale    []string `json:"stale,omitempty"`
	Revived  []string `json:"revived,omitempty"`
	Archived []string `json:"archived,omitempty"`
	Deleted  []string `json:"deleted,omitempty"`
	// What the merge pass did: skills merged into others, skills it made and skills it changed
	Merges  []Merge  `json:"merges,omitempty"`
	Created []string `json:"created,omitempty"`
	Changed []string `json:"changed,omitempty"`
	// What the merge pass said at the end, empty when it did not run
	Words string `json:"words,omitempty"`
	// Why the run or its merge pass failed, empty when it did not
	Failure string `json:"failure,omitempty"`
	// Everything it did was put back
	Undone bool `json:"undone,omitempty"`
	// Snapshot of the skills taken before it changed them, empty for a run that changed nothing or took none
	Snapshot string `json:"snapshot,omitempty"`
}

// One line of what the run did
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
		return "Nothing to mark or archive. The merge pass said what it would merge."
	}
	return "Nothing to tidy."
}

// What the curator keeps of a profile between runs, in curator/state.json of its folder
type state struct {
	Paused  bool      `json:"paused,omitempty"`
	LastRun time.Time `json:"last_run,omitzero"`
	Runs    int       `json:"runs,omitempty"`
	// First look of the curator at the profile, which starts the clock of the first run
	Since time.Time `json:"since,omitzero"`
	// Runs newest last
	History []Run `json:"history,omitempty"`
}

// When the clock of the next run started: the last run, or before any run the curator's first look at the profile. Zero before both
func (s state) clock() time.Time {
	if s.LastRun.IsZero() {
		return s.Since
	}
	return s.LastRun
}

// Something a run tells as it goes: a step it took, or what it does now
type Event struct {
	Line, Status string
	// How the line reads, plain when unspecified
	Tone curatorv1.Tone
}

var (
	ErrRunning = errors.New("The curator is already running for this profile.")
	ErrIdle    = errors.New("The curator is not running for this profile.")
	ErrNoRun   = errors.New("That run is no longer in the history.")
	// Why a run stopped before its end: the user stopped it, or the profile's folder moved or went
	errStopped = errors.New("You stopped the curator.")
	errMoved   = errors.New("The profile's folder moved or went, so the curator stopped.")
	// The profile is no longer there, so nothing of it is written where its folder was
	errGone = errors.New("The profile no longer exists, so the curator's work was not saved.")
)

// The curator of every profile, its merge pass a run of the runner host on the model its helper task names
type Curator struct {
	config    *config.Config
	skills    *skills.Registry
	runner    *runner.Registry
	sessions  *sessions.Registry
	tools     *tools.Registry
	providers *provider.Registry

	mu sync.Mutex
	// Runs going on in this icebath, by profile
	going map[string]*going
}

// A run going on in this icebath: what stops it, saying why, and what closes once it returned
type going struct {
	stop func(cause error)
	done chan struct{}
}

func (*Curator) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Skill curator"}}
}

// The curator as a service of this icebath
func (c *Curator) Service() runner.Service {
	return runner.Service{Name: "curator", Title: "Curator", About: "Tidies the skills in this icebath's profiles when a run is due",
		Claims: true}
}

// Looks every so often while the service runs whether a run is due for each profile this icebath schedules, and starts it
func (c *Curator) Start(ctx context.Context, host *runner.Runner) error {
	return runner.Every(ctx, func() time.Duration { return tick }, func(ctx context.Context) error {
		names, err := profile.Names(c.config)
		if err != nil {
			log.Debug().Err(err).Msg("the curator could not list the profiles")
			return nil
		}
		now := time.Now()
		for _, name := range names {
			// Only a profile whose schedules this icebath holds and no stop of icebath holds, found without making a folder for a name that
			// has none
			if !host.Starts(name) {
				continue
			}
			cfg, err := c.config.Of(name)
			if err != nil || !c.due(ctx, cfg, now) {
				continue
			}
			if err := c.Begin(cfg, false, nil, nil); err != nil && !errors.Is(err, ErrRunning) {
				log.Warn().Str("profile", name).Err(err).Msg("a curator run did not start")
			}
		}
		return nil
	})
}

// Stops the run of the profile going on in this icebath before the profile's folder moves or goes, and waits for it to end, so nothing of
// it is written once the folder moved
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
		return errors.New("The curator's run on the profile did not stop in time.")
	}
}

// Why the profile's folder can't move or go now: a run of its curator goes on in this icebath or another. Empty when none does
func (c *Curator) Holds(name string) string {
	cfg, err := c.config.Of(name)
	if err != nil || !c.running(cfg) {
		return ""
	}
	return "The curator is tidying the profile's skills. Stop it in Curator, or wait for it to end."
}

func (c *Curator) scope(cfg *config.Config) *skills.Scope { return c.skills.Scope(cfg, "") }

func folder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "curator")
}

func statePath(cfg *config.Config) string { return filepath.Join(folder(cfg), "state.json") }

// Lock a run holds for its whole length, which every icebath of the profile tries before it runs
func runLock(cfg *config.Config) string { return filepath.Join(folder(cfg), "run.lock") }

func (c *Curator) read(cfg *config.Config) state {
	var st state
	if data, err := os.ReadFile(statePath(cfg)); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

// Changes the state of the profile with its file locked, saving what the change makes. A profile another icebath moved or deleted is let
// go, so nothing of it is written again where its folder was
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

// Whether a run of the profile goes on in this icebath or another: its run lock is held
func (c *Curator) running(cfg *config.Config) bool {
	c.mu.Lock()
	_, own := c.going[cfg.Profile()]
	c.mu.Unlock()
	if own {
		return true
	}
	// A profile no run ever locked has no lock file, and the look makes none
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

// Takes the run lock of the profile, waiting a moment for a look at whether a run goes on to let go of it: ErrRunning while a run of the
// profile goes on in this icebath or another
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
		return nil, fmt.Errorf("The curator could not take its lock in the profile's folder: %w", err)
	}
	return release, nil
}

// Pauses the curator's own runs of the profile, or lets them go on
func (c *Curator) Pause(cfg *config.Config, paused bool) error {
	return c.change(cfg, func(st *state) { st.Paused = paused })
}

// Whether a run of the profile is due: on, not paused, not running, its interval past and the user away long enough, which only the
// sessions a user works in tell, never those runs start such as scheduled jobs and the curator's own. And the computer on the wall
// where On battery holds upkeep
func (c *Curator) due(ctx context.Context, cfg *config.Config, now time.Time) bool {
	if !cfg.GetBool(curatorconfig.Enabled) {
		return false
	}
	st := c.read(cfg)
	if st.Paused || c.running(cfg) {
		return false
	}
	// The first look at a profile starts the clock and runs nothing, so a new profile is first tidied one interval later, never on the tick
	// the curator first sees it
	if st.clock().IsZero() {
		if err := c.change(cfg, func(fresh *state) {
			if fresh.clock().IsZero() {
				fresh.Since = now
			}
		}); err != nil {
			log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("the curator could not start the clock of the profile")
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
	// A run calls models through every cluster of skills, so it waits for the wall as On battery says of upkeep
	return !power.Held(cfg, power.Upkeep, "The curator run for "+cfg.Profile())
}

// Starts a run of the profile in the background, or a preview that changes nothing: emit hears each step as it goes and ended the run once
// it is over, when given, answering whether its end reached someone. With nobody to hear its end, the user on the profile is told what it
// did. The run keeps to the profile it began on, even when the one in use changes while it goes on. ErrRunning when a run of the profile
// goes on in this icebath or another
func (c *Curator) Begin(cfg *config.Config, preview bool, emit func(Event), ended func(Run, error) bool) error {
	cfg, err := cfg.Of(cfg.Profile())
	if err != nil {
		return err
	}
	release, err := c.hold(cfg)
	if err != nil {
		return err
	}
	if emit == nil {
		emit = func(Event) {}
	}
	host := c.runner.Host()
	name := cfg.Profile()
	ctx, stop := context.WithCancelCause(host.Context())
	g := &going{stop: stop, done: make(chan struct{})}
	c.mu.Lock()
	if c.going == nil {
		c.going = map[string]*going{}
	}
	c.going[name] = g
	c.mu.Unlock()
	host.Go(name, func(context.Context) {
		run, err := c.run(ctx, cfg, preview, emit)
		// A run stopped by icebath, the user or a profile move does not need a notification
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

// Tells the user on the profile what a run nobody watched did, when it changed something or failed
func (c *Curator) tell(cfg *config.Config, run Run) {
	done := run.done()
	switch {
	case run.Preview || done == 0 && run.Failure == "":
		return
	case done == 0:
		c.runner.Host().Tell(cfg, "The curator ran while you were away and ran into a problem. "+strs.Full(run.Failure))
	default:
		text := "The curator tidied your skills while you were away. " + run.Summary()
		if run.Failure != "" {
			text += " " + strs.Full(run.Failure)
		}
		text += " Runs in /curator shows what it did"
		if cfg.GetBool(skillsconfig.Ledger) {
			text += " and puts it back"
		}
		c.runner.Host().Tell(cfg, text+".")
	}
}

// Stops the run of the profile going on in this icebath, or the merge pass of one going on in another, whose run then ends: what came of it
// as a user reads it, ErrIdle when no run goes on
func (c *Curator) Halt(cfg *config.Config) (string, error) {
	name := cfg.Profile()
	c.mu.Lock()
	g := c.going[name]
	c.mu.Unlock()
	if g != nil {
		g.stop(errStopped)
		return "The curator is stopping. Its changes so far are saved in Runs.", nil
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
		return "The curator is stopping in the icebath running it. Its changes so far are saved in Runs.", nil
	case c.running(cfg):
		return "", errors.New("Another icebath is checking the profile's skills, which takes only a moment.")
	}
	return "", ErrIdle
}

// Why the run stopped before its end, as a user reads it
func stopped(ctx context.Context) string {
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause.Error()
	}
	return "icebath stopped, so the curator stopped."
}

// One run with the lock held: a snapshot of the skills first where the profile backs them up, then idle skills marked and archived, old
// archived ones deleted, then the merge pass when the profile lets a model merge skills. Kept in the history with its snapshot, which goes
// when the run changed nothing
func (c *Curator) run(ctx context.Context, cfg *config.Config, preview bool, emit func(Event)) (Run, error) {
	scope := c.scope(cfg)
	run := Run{ID: strs.Random(6), Started: time.Now().UTC(), Preview: preview}
	if c.before(cfg, scope, &run, emit) {
		emit(Event{Status: "Looking at how each skill was used..."})
		needed := c.needs(ctx, cfg, scope)
		switch err := c.transitions(ctx, cfg, scope, needed, &run, emit); {
		case ctx.Err() != nil:
			run.Failure = stopped(ctx)
		case err != nil:
			run.Failure = "The skills could not be read. " + strs.Sentence(err.Error())
		}
		if run.Failure == "" && cfg.GetBool(curatorconfig.Consolidate) {
			if candidates := c.candidates(scope, needed); len(candidates) > 1 {
				c.merge(ctx, cfg, scope, &run, candidates, emit)
			} else {
				emit(Event{Line: "Fewer than two skills may be merged, so the merge pass did not run."})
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

// Skills something else loads by name, which the curator never archives or merges: those the system prompt points at, those of the
// profile's bundles, those every session loads and those its scheduled jobs load. Names are kept lower cased, as given and by their last
// part, the way a job finds its skills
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
			log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("the curator could not read the scheduled jobs")
		}
		for _, job := range jobs {
			add(job.Skills...)
		}
	}
	return out
}

// Whether the curator tends the skill, and whether it is bundled: it tends one it may manage that the agent wrote or the user adopted,
// and a bundled one it may archive. The origins answer for every skill of one pass over them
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

// Each skill of the profile once, by its name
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

// Marks the skills it tends idle past the stale age stale, archives those idle past the archive age and makes those used again active,
// then deletes archived ones past their time. Pinned and locked skills and those something else loads are left as they are, and a skill
// with no record yet starts its clock now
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
	// Where the skills come from is read once for the pass, and again after each archive, which moves a folder and may change the
	// suppressed list
	origins := scope.Origins()
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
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
		// A built-in skill never used, read or changed and never seen starts its clock now, a stale mark taken off, rather than being judged
		// by when its record was made, as alpha's curator does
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
			emit(Event{Line: name + " is in use again."})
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

// When the skill was last used, viewed or changed, otherwise when it was first seen or made
func since(record *skills.Record) time.Time {
	for _, stamp := range []string{record.Activity(), record.FirstSeenAt, record.CreatedAt} {
		if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
			return at
		}
	}
	return time.Now()
}

// Lines of the skills the merge pass may work on, with how they were used: those the agent wrote or the user adopted, never bundled,
// disabled, pinned, locked or archived ones, nor those something else loads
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

// What the merge pass runs on, as the settings of its helper task name it: a provider of the profile, a model and a reasoning effort, the
// profile's own for each it leaves empty. And its speed, normal where it names none
type route struct {
	provider, model, effort, speed string
}

// The route of the merge pass, and the line telling when its helper task names a provider the profile no longer has, which gives way to the
// profile's own
func (c *Curator) route(cfg *config.Config) (route, string) {
	held := auxiliary.Held(cfg, c.providers, curatorconfig.Task)
	if held.Missing != "" {
		return route{effort: held.Effort, speed: held.Speed}, "The curator's helper model is set to " + held.Missing + ", which this " +
			"profile no longer has, so the merge pass runs on the profile's own model."
	}
	return route{provider: held.Provider, model: held.Model, effort: held.Effort, speed: held.Speed}, ""
}

// Runs the merge pass as a run of the runner host, with the skill tools alone and the guards of a review on them, in a session no list of
// sessions shows and deleted once it ended, following the change log as it goes so each merge is told when it lands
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
	text += "\n\nSkills you may merge or archive, with how they were used:\n" + strings.Join(candidates, "\n")
	disabled := cfg.GetStringSlice(toolsconfig.Disabled)
	for _, def := range c.tools.Tools() {
		if !slices.Contains(allowed, def.Name) && !slices.Contains(disabled, def.Name) {
			disabled = append(disabled, def.Name)
		}
	}
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Origin: run.ID, Title: "Skill curator", Text: text,
		Display: "Merging skills that overlap", Provider: on.provider, Model: on.model, Effort: on.effort, Speed: on.speed,
		Settings: map[string]any{toolsconfig.Disabled: disabled}, Unattended: true, Hidden: true, Steps: mergeSteps,
		Scope: func(ctx context.Context) context.Context { return skills.As(skills.Review(ctx), skills.ActorCurator) }}
	began := time.Now()
	ended := make(chan *runner.Run, 1)
	emit(Event{Status: "Merging skills that overlap..."})
	_, err := host.Dispatch(ctx, request, func(finished *runner.Run) { ended <- finished })
	if err != nil {
		run.Failure = "The merge pass did not start. " + strs.Sentence(err.Error())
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
				if store, err := c.sessions.Of(cfg); err == nil {
					if _, err := store.Delete(context.WithoutCancel(ctx), session); err != nil {
						log.Debug().Str("profile", cfg.Profile()).Str("session", session).Err(err).
							Msg("A merge pass's session was not deleted")
					}
				}
			}
			return
		case <-stopping:
			stopping = nil
			host.CancelOf(cfg.Profile(), Source, run.ID, stopped(ctx))
		case <-ticker.C:
			c.collect(scope, began, run, seen, emit)
			emit(Event{Status: "Merging skills that overlap, " + strs.Rounded(time.Since(began)) + " so far..."})
		}
	}
}

// Takes the changes the curator logged since the merge pass began into the run, telling each one new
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
			emit(Event{Line: "Made " + entry.Skill + "."})
		case "patch", "edit", "write_file", "remove_file":
			if !slices.Contains(run.Changed, entry.Skill) {
				run.Changed = append(run.Changed, entry.Skill)
				emit(Event{Line: "Changed " + entry.Skill + "."})
			}
		}
	}
}

// State of the curator of the profile, with its runs newest first
func (c *Curator) State(cfg *config.Config) (paused, running bool, last time.Time, runs int, history []Run) {
	st := c.read(cfg)
	history = slices.Clone(st.History)
	slices.Reverse(history)
	return st.Paused, c.running(cfg), st.LastRun, st.Runs, history
}

// When the next run of the profile is due once the user is away: one interval after its last run, or before any run one interval after
// the curator first looked at it. Zero before the curator's first look
func (c *Curator) Next(cfg *config.Config) time.Time {
	start := c.read(cfg).clock()
	if start.IsZero() {
		return time.Time{}
	}
	return start.Add(cfg.GetDuration(curatorconfig.Every))
}

// Puts back every change the run made, newest first, through the change log, each logged as a change of the user's. Answers what came
// of it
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
		return "", errors.New("A preview changed nothing, so there is nothing to put back.")
	case run.Undone:
		return "", errors.New("That run was put back already.")
	case !cfg.GetBool(skillsconfig.Ledger):
		return "", errors.New("Changes to skills are not recorded, so the run can't be undone. Turn on History in the Skills options.")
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
			if err := scope.Rollback(ctx, entry.ID); err != nil {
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
	message := "Put back " + strs.Count(restored, "change") + " of the run."
	if len(failed) > 0 {
		message += " These could not be put back: " + strs.And(strs.Unique(failed)) + "."
	}
	return message, nil
}
