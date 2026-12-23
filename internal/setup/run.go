package setup

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// How a first run ended, as Change.Ended and the Watch stream name it.
const (
	EndFinished = "finished"
	EndSkipped  = "skipped"
	EndReplaced = "replaced"
)

// dueWait bounds how long a State reader waits for a boot computation still working out the answer before it answers live.
const dueWait = 8 * time.Second

// bootTries is how many times an answer is worked out again when the progress file moved while it was worked out.
const bootTries = 2

// State is the first-run answer a client asks on every launch.
type State struct {
	Profile string
	// Due is true when setup is due: a run is in progress, a required step is not configured, or no run was ever started or finished
	// and this operating system user never used icebath on this computer.
	Due bool
	// Ready is true when no required step is missing, so the agent can reply.
	Ready bool
	// Current is the step the run shows next, or empty when nothing waits.
	Current string
	// Way is the chosen mode.
	Way string
	// Started and Finished are when the run started and finished, zero when not reached.
	Started, Finished time.Time
	// Revision is a deterministic digest of progress and visible step states.
	Revision string
	// Attention is what setup needs from the person now, and Alone the one required step to take by itself when it is AttendStep.
	Attention Attention
	Alone     string
}

// Attention says what setup needs from the person now.
type Attention int

const (
	// Nothing: setup finished, or no required step needs the person.
	AttendNothing Attention = iota
	// One required step needs the person while setup is not due, and taking that step alone is enough.
	AttendStep
	// The run: setup is due and no run finished, or more than one required step needs the person.
	AttendRun
)

// Attending works out what setup needs from the person for plan and progress, where due says whether setup is due for the caller. A
// required step the person skipped in a run that finished needs them no more. One required step that needs them while setup is not due
// is taken alone, and step names it. The run is needed when setup is due and no run finished, or when required steps still need the
// person otherwise. A finished plan needs nothing.
func Attending(plan firstrun.Plan, progress firstrun.Progress, due bool) (attention Attention, step string) {
	if plan.Finished {
		return AttendNothing, ""
	}
	finished := !progress.Finished.IsZero()
	var needs []string
	for _, need := range plan.Needs {
		if !finished || !slices.Contains(progress.Skipped, need.ID) {
			needs = append(needs, need.ID)
		}
	}
	switch {
	case !due && len(needs) == 1:
		return AttendStep, needs[0]
	case due && !finished, len(needs) > 0:
		return AttendRun, ""
	}
	return AttendNothing, ""
}

// Way is one mode of the run with its words.
type Way struct {
	ID, Title, About string
}

// Ways lists every mode of the run in the order a client offers them.
func Ways() []Way {
	return []Way{
		{ID: firstrun.Quick, Title: "Quick", About: "Set your language and model, then finish configuring enabled features"},
		{ID: firstrun.Full, Title: "Full", About: "Review every setup step, including completed steps"},
		{ID: firstrun.Blank, Title: "Blank", About: "Set up the essentials and turn off optional features"},
		{ID: firstrun.Import, Title: "Import", About: "Set up the essentials and import settings from another agent"},
	}
}

// WayStep returns the step a run in way starts with: the blank-slate step for the blank mode, and the last import step that applies on
// this computer for the import mode. It is empty for the other modes, and when the plan holds no such step.
func WayStep(plan firstrun.Plan, way string) string {
	id := ""
	switch way {
	case firstrun.Blank:
		id = Blanked
	case firstrun.Import:
		for _, row := range plan.Rows {
			if slices.Contains(row.Step.Ways, firstrun.Import) && !row.Step.Found.Absent {
				id = row.Step.ID
			}
		}
	}
	if row, ok := plan.Row(id); ok && !row.Step.Found.Absent {
		return id
	}
	return ""
}

// Change notifies listeners that first-run state may have moved. An empty Profile covers all profiles.
// Ended names how a run ended when one did. Window limits desktop-local notifications to one window when set.
type Change struct {
	Profile, Ended, Window string
}

// listener is one Listen subscription.
type listener struct {
	fn func(Change)
}

// watcher records an active Watch stream for a profile and window.
type watcher struct {
	profile, window string
}

// Watching registers window as actively watching profile's first-run state until the returned function is called.
func (s *Setup) Watching(profile, window string) (stop func()) {
	w := &watcher{profile: profile, window: window}
	s.lmu.Lock()
	if s.watchers == nil {
		s.watchers = map[*watcher]struct{}{}
	}
	s.watchers[w] = struct{}{}
	s.lmu.Unlock()
	return sync.OnceFunc(func() {
		s.lmu.Lock()
		delete(s.watchers, w)
		s.lmu.Unlock()
	})
}

// hasOtherWatcher reports whether another active Watch stream is open for profile.
func (s *Setup) hasOtherWatcher(profile, window string) bool {
	s.lmu.Lock()
	defer s.lmu.Unlock()
	for w := range s.watchers {
		if w.profile == profile && (window == "" || w.window != window) {
			return true
		}
	}
	return false
}

// Listen calls fn whenever a profile's first-run state may have moved, until stop is called. fn runs on the changing goroutine and
// must not block.
func (s *Setup) Listen(fn func(Change)) (stop func()) {
	l := &listener{fn: fn}
	s.lmu.Lock()
	if s.listeners == nil {
		s.listeners = map[*listener]struct{}{}
	}
	s.listeners[l] = struct{}{}
	s.lmu.Unlock()
	return sync.OnceFunc(func() {
		s.lmu.Lock()
		delete(s.listeners, l)
		s.lmu.Unlock()
	})
}

// notify sends c to every active listener without invalidating cached profile answers.
func (s *Setup) notify(c Change) {
	s.lmu.Lock()
	fns := make([]func(Change), 0, len(s.listeners))
	for l := range s.listeners {
		fns = append(fns, l.fn)
	}
	s.lmu.Unlock()
	for _, fn := range fns {
		fn(c)
	}
}

// changed forgets the cached answer the change makes stale and notifies every listener.
func (s *Setup) changed(c Change) {
	s.dues.forget(c.Profile)
	s.notify(c)
}

// dueKey partitions cached first-run answers by profile, caller locality, and remote caller language.
type dueKey struct {
	profile string
	here    bool
	lang    string
}

// dueKeyOf returns the cache key for profile and caller.
func dueKeyOf(ctx context.Context, profile string, caller Caller) dueKey {
	if caller.Here {
		return dueKey{profile: profile, here: true}
	}
	return dueKey{profile: profile, here: false, lang: spokenID(ctx)}
}

// keptMost caps the cached answers, which grow with profiles and with the languages remote callers are answered in.
const keptMost = 512

// dues caches each profile's first-run answer. Every writer that can move an answer forgets it, settings changes forget them all, and a
// stamp of the progress file catches edits no writer in this process saw. An answer is cached only when the progress file held still
// while it was worked out and no writer landed meanwhile, so an answer computed while a change landed never sits as current.
type dues struct {
	mu sync.Mutex
	// generation counts writes so an answer computed across a write is not cached.
	generation uint64
	kept       map[dueKey]keptDue
	// following is true once settings changes are followed, without which nothing is cached.
	following bool
	// boot is closed when the boot computation finished, and nil when none was started.
	boot chan struct{}
}

// keptDue is one cached answer with the progress file stamp it was worked out against.
type keptDue struct {
	state State
	stamp string
}

// follow forgets every cached answer whenever any settings or secrets file changes, until ctx ends.
func (d *dues) follow(ctx context.Context, cfg *config.Config, changed func()) {
	d.mu.Lock()
	if d.following {
		d.mu.Unlock()
		return
	}
	d.following = true
	d.mu.Unlock()
	stop := cfg.Follow(changed)
	context.AfterFunc(ctx, func() {
		stop()
		d.mu.Lock()
		d.following, d.kept = false, nil
		d.generation++
		d.mu.Unlock()
	})
}

// current returns the generation now, which every write moves on.
func (d *dues) current() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.generation
}

// forget drops every cached answer for profile, or every answer when profile is empty.
func (d *dues) forget(profile string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.generation++
	if profile == "" {
		d.kept = nil
		return
	}
	for key := range d.kept {
		if key.profile == profile {
			delete(d.kept, key)
		}
	}
}

// begin marks a boot computation as running, so readers wait for it from now on, and returns the call that finishes it.
func (d *dues) begin() func(work func()) {
	done := make(chan struct{})
	d.mu.Lock()
	d.boot = done
	d.mu.Unlock()
	return func(work func()) {
		defer close(done)
		work()
	}
}

// await waits for a running boot computation, at most dueWait or until ctx ends.
func (d *dues) await(ctx context.Context) {
	d.mu.Lock()
	boot := d.boot
	d.mu.Unlock()
	if boot == nil {
		return
	}
	timer := time.NewTimer(dueWait)
	defer timer.Stop()
	select {
	case <-boot:
	case <-timer.C:
	case <-ctx.Done():
	}
}

// cached returns the answer kept for key when it still matches stamp, the generation a fresh computation starts from, and whether
// answers are cached at all.
func (d *dues) cached(key dueKey, stamp string) (State, bool, uint64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if k, ok := d.kept[key]; ok && d.following && k.stamp == stamp {
		return k.state, true, d.generation, true
	}
	return State{}, false, d.generation, d.following
}

// store caches state for key when no write landed since generation and the progress file held still between before and after.
func (d *dues) store(key dueKey, state State, generation uint64, before, after string) bool {
	if before != after {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.following || generation != d.generation {
		return false
	}
	if d.kept == nil {
		d.kept = map[dueKey]keptDue{}
	}
	if _, exists := d.kept[key]; !exists && len(d.kept) >= keptMost {
		clear(d.kept)
	}
	d.kept[key] = keptDue{state: state, stamp: after}
	return true
}

// stamp identifies the progress file's current version by size and modification time.
func stamp(cfg *config.Config) string {
	info, err := os.Stat(path(cfg))
	if err != nil {
		return ""
	}
	return strconv.FormatInt(info.Size(), 10) + ":" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
}

// State answers whether first-run setup is due for cfg's profile. A boot computation still running is waited for (bounded), a cached
// answer that still holds is returned at once, and otherwise the answer is worked out live and cached.
func (s *Setup) State(ctx context.Context, cfg *config.Config, caller Caller) State {
	s.dues.await(ctx)
	return s.answer(ctx, cfg, caller)
}

// answer returns the cached answer for cfg's profile and caller, or works it out and caches it. A boot computation calls it directly,
// since it must not wait for itself.
func (s *Setup) answer(ctx context.Context, cfg *config.Config, caller Caller) State {
	var state State
	key := dueKeyOf(ctx, cfg.Profile(), caller)
	for range bootTries {
		before := stamp(cfg)
		kept, ok, generation, caching := s.dues.cached(key, before)
		if ok {
			return kept
		}
		var stored bool
		if state, stored = s.work(ctx, cfg, caller, key, generation, before); stored || !caching || ctx.Err() != nil {
			return state
		}
	}
	return state
}

// work computes cfg's answer and caches it when nothing moved meanwhile, reporting whether it was cached. The inspection it reads may
// be one another caller started earlier, so the answer is kept only when that inspection began at generation too: one a write overtook
// found the state from before the write.
func (s *Setup) work(ctx context.Context, cfg *config.Config, caller Caller, key dueKey, generation uint64, before string) (State, bool) {
	progress, err := s.Progress(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("Treating unreadable setup progress as empty")
	}
	steps, looked, ok := s.lookSince(ctx, cfg, caller)
	plan := firstrun.Make(steps, progress)
	state := State{
		Profile:  cfg.Profile(),
		Due:      due(plan, progress, caller.Here),
		Ready:    len(plan.Needs) == 0,
		Current:  plan.Current,
		Way:      plan.Way,
		Started:  progress.Started,
		Finished: progress.Finished,
		Revision: firstrun.Digest(plan, progress),
	}
	state.Attention, state.Alone = Attending(plan, progress, state.Due)
	if !ok || ctx.Err() != nil || looked != generation {
		return state, false
	}
	return state, s.dues.store(key, state, generation, before, stamp(cfg))
}

// Due reports whether first-run setup is due for plan, progress, and caller.
func Due(plan firstrun.Plan, progress firstrun.Progress, caller Caller) bool {
	return due(plan, progress, caller.Here)
}

// due reports whether setup is due: a run is in progress, a required step is not configured, or, when here is true with no choice made
// yet (no run started or finished), this operating system user never used icebath on this computer.
func due(plan firstrun.Plan, progress firstrun.Progress, here bool) bool {
	if plan.Due {
		return true
	}
	return here && !plan.Finished && plan.Current != "" && progress.Started.IsZero() && freshInstall()
}

// freshInstall reports whether this OS user has never used icebath on this computer, from every data folder the machine names and a
// marker no setting moves, so a profile added to a used install never counts as a first install.
func freshInstall() bool {
	_, used := install.Used()
	return !used
}

// markUsed records this computer as used, so a chat or a key added later never makes it look like a first install again.
func markUsed() {
	if err := install.MarkUsed(); err != nil {
		log.Debug().Err(err).Msg("Failed to record that icebath was used on this computer")
	}
}

// Start begins or resumes the first run a client drives. A finished run is never reopened by a late start unless a different way is
// chosen or rerun is true. A freshLaunch start begins again instead of resuming an abandoned run unless another window is actively
// watching the profile. resumed reports that a run already in progress was returned.
func (s *Setup) Start(ctx context.Context, cfg *config.Config, caller Caller, freshLaunch, rerun bool, way string) ([]firstrun.Step,
	firstrun.Progress, bool, error) {
	way = strings.ToLower(strings.TrimSpace(way))
	if way != "" && !firstrun.Way(way) {
		return nil, firstrun.Progress{}, false, fmt.Errorf("Setup mode %s is not one of the modes. The modes are %s.", strs.Typed(way),
			strs.And(firstrun.Ways))
	}
	steps := s.Look(ctx, cfg, caller)
	s.mu.Lock()
	progress, err := read(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("Treating unreadable setup progress as empty")
	}
	now := time.Now().UTC()
	open, ended, resumed := progress.Open(), "", false
	switch {
	case rerun:
		if open {
			ended = EndReplaced
		}
		progress.Again(now)
	case !progress.Finished.IsZero():
		if way == "" || way == progress.Chosen() {
			s.mu.Unlock()
			return steps, progress, false, nil
		}
	case freshLaunch && open && !s.hasOtherWatcher(cfg.Profile(), caller.Window):
		ended = EndReplaced
		progress.Again(now)
	case open:
		resumed = true
	default:
		progress.Begin(now)
	}
	if way != "" {
		progress.Choose(way, now)
	}
	err = write(cfg, progress)
	s.mu.Unlock()
	if err != nil {
		return steps, progress, resumed, err
	}
	s.changed(Change{Profile: cfg.Profile(), Ended: ended})
	return steps, progress, resumed, nil
}

// Skip ends the open first run, skipping every step still waiting. skipped is false when no run was open or due, and nothing changed.
func (s *Setup) Skip(ctx context.Context, cfg *config.Config, caller Caller) (bool, []firstrun.Step, firstrun.Progress, error) {
	steps := s.Look(ctx, cfg, caller)
	s.mu.Lock()
	progress, err := read(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("Treating unreadable setup progress as empty")
	}
	plan := firstrun.Make(steps, progress)
	if !progress.Open() && !due(plan, progress, caller.Here) {
		s.mu.Unlock()
		return false, steps, progress, nil
	}
	now := time.Now().UTC()
	for _, row := range plan.Left() {
		progress.Skip(row.Step.ID, now)
	}
	progress.Finish(now)
	err = write(cfg, progress)
	s.mu.Unlock()
	if err != nil {
		return false, steps, progress, err
	}
	if caller.Here {
		markUsed()
	}
	s.changed(Change{Profile: cfg.Profile(), Ended: EndSkipped})
	return true, steps, progress, nil
}

// desktop records the local desktop app's connections in this process.
type desktop struct {
	// seen is true after the first connection, and settled once a fresh install's record was written or found unneeded.
	seen, settled bool
}

// NotifyDesktop wakes the Watch streams of window, whose answer changed when the window proved it is the desktop app on this machine.
func (s *Setup) NotifyDesktop(window string) {
	s.notify(Change{Window: window})
}

// Desktop runs the first-run work for the launch profile when this machine's desktop app connects. The first connection in this
// process records a fresh install, so setup stays due until a run ends even when this launch misses it, and works out the due answer
// in the background, so the app's first State call waits for it instead of competing with the rest of startup. The server outlives app
// launches, so a later connection retries a record an earlier one could not write.
func (s *Setup) Desktop() {
	s.dmu.Lock()
	first, settled := !s.desktop.seen, s.desktop.settled
	s.desktop.seen = true
	s.dmu.Unlock()
	if !first && settled {
		return
	}
	cfg, ctx := s.config, s.own
	finish := func(work func()) { work() }
	if first {
		finish = s.dues.begin()
	}
	if !s.spawn(func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error().Any("panic", r).Msg("First-run desktop work panicked")
			}
		}()
		finish(func() {
			if !settled {
				if err := s.latch(cfg); err != nil {
					log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("Failed to record a fresh install for first-run setup")
				} else {
					s.dmu.Lock()
					s.desktop.settled = true
					s.dmu.Unlock()
				}
			}
			if first {
				s.answer(ctx, cfg, Caller{Here: true})
			}
		})
	}) {
		// Nothing works the answer out on a setup that closed, so nothing waits for it.
		finish(func() {})
	}
}

// latch starts the first run on a computer this OS user never used icebath on, so setup stays due until a run ends even when this
// launch misses it. The run is recorded first, then the computer is marked used, so a chat or a key added before setup runs does not
// take setup away.
func (s *Setup) latch(cfg *config.Config) error {
	if !freshInstall() {
		return nil
	}
	s.mu.Lock()
	progress, err := read(cfg)
	if err != nil || !progress.Started.IsZero() || !progress.Finished.IsZero() {
		s.mu.Unlock()
		return nil
	}
	progress.Begin(time.Now().UTC())
	err = write(cfg, progress)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	markUsed()
	s.changed(Change{Profile: cfg.Profile()})
	return nil
}
