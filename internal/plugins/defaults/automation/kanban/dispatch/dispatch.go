package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
	profiles "github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Dispatcher runs periodic passes over boards to settle dead attempts, promote waiting tasks, split triage items, and start ready work.
type Dispatcher struct {
	config *config.Config
	boards *board.Boards
	host   *runner.Runner
	plans  *triage.Triage
	skills *skills.Registry
	// Provider types and model catalogs used to tell, before a worker starts, whether its turn would have a model.
	providers *provider.Registry
	catalog   *models.Registry

	mu sync.Mutex
	// Active attempts keyed by board slug and task ID.
	attempts map[string]*attempt
	// Unreadable boards skipped until their DB file changes or brokenWait elapses, keyed by slug.
	broken map[string]fileState
	// Consecutive passes with ready work where nothing started, the last block summary, and last warning time per board.
	stuck    map[string]int
	withheld map[string]string
	warned   map[string]time.Time
	// Last retention purge timestamp per board.
	tidied map[string]time.Time
	// Settled attempt counts per board since the last dispatch pass.
	settled map[string]*tally
	// Recent counted crashes per board used to detect systemic failures.
	crashes map[string][]crash
	// Tracks whether dispatch was disabled on the previous tick and the current memory-derived task cap for change logging.
	off     bool
	derived int
	// Last logged memory pressure level per board.
	pressure map[string]string
}

func New(cfg *config.Config, boards *board.Boards, host *runner.Runner, plans *triage.Triage, skillset *skills.Registry,
	providers *provider.Registry, catalog *models.Registry) *Dispatcher {
	return &Dispatcher{config: cfg, boards: boards, host: host, plans: plans, skills: skillset, providers: providers, catalog: catalog,
		attempts: map[string]*attempt{}, broken: map[string]fileState{}, stuck: map[string]int{}, withheld: map[string]string{},
		warned: map[string]time.Time{}, tidied: map[string]time.Time{}, settled: map[string]*tally{}, crashes: map[string][]crash{}}
}

// Sources returns the runner source metadata for board tasks.
func (d *Dispatcher) Sources() []runner.Source {
	return []runner.Source{{Name: board.Source, Title: "Task board"}}
}

// Delay before the first dispatch pass after startup or board creation.
const firstPass = 5 * time.Second

// Service describes the kanban dispatcher service for the runner host.
func (d *Dispatcher) Service() runner.Service {
	return runner.Service{Name: "kanban", Title: "Kanban", About: "Starts ready board tasks and settles their attempts",
		Claims: true}
}

// Start polls active boards on the configured interval, blocking without a timer while no boards exist.
func (d *Dispatcher) Start(ctx context.Context, _ *runner.Runner) error {
	first := true
	for {
		if !d.boards.Any() {
			first = true
			if !d.boards.Await(ctx) {
				return nil
			}
		}
		wait := d.config.GetDuration(kanbanconfig.Interval)
		if first {
			wait, first = firstPass, false
		}
		timer := time.NewTimer(max(wait, time.Second))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if err := d.tick(ctx); err != nil && ctx.Err() == nil {
			return err
		}
	}
}

// tick runs one dispatch pass across all unarchived boards if task starting is enabled.
func (d *Dispatcher) tick(ctx context.Context) error {
	on := d.config.GetBool(kanbanconfig.Enabled)
	d.mu.Lock()
	changed := on == d.off
	d.off = !on
	d.mu.Unlock()
	switch {
	case changed && !on:
		log.Info().Msg("Task starting is disabled in settings, skipping board dispatch")
	case changed:
		log.Info().Msg("Task starting is enabled in settings, resuming board dispatch")
	}
	if !on {
		return nil
	}
	boards, err := d.boards.List(false)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to list boards for dispatch pass")
		return nil
	}
	for _, listed := range boards {
		if ctx.Err() != nil {
			return nil
		}
		// Skip uninitialized boards so a dispatch pass does not create the default board.
		if !d.boards.Made(listed.Slug) {
			continue
		}
		store := d.open(listed.Slug)
		if store == nil {
			continue
		}
		if _, err := d.over(ctx, store, false, 0, 0); err != nil && ctx.Err() == nil {
			log.Warn().Str("board", listed.Slug).Err(err).Msg("Dispatch pass failed for board")
		}
	}
	return nil
}

// Cooldown before retrying a board database that failed to open while unchanged.
const brokenWait = 5 * time.Minute

// fileState captures a board database file's path, settled state, and check timestamp.
type fileState struct {
	path    string
	version string
	settled bool
	seen    time.Time
}

// same reports whether two fileState snapshots share the same path and version.
func (f fileState) same(other fileState) bool {
	return f.path == other.path && f.version == other.version
}

// open opens a board store, skipping recently broken files until their path or version changes or brokenWait expires.
func (d *Dispatcher) open(slug string) *board.Store {
	path := filepath.Join(d.boards.Folder(slug), "kanban.db")
	now := fileState{path: path, seen: time.Now()}
	now.version, now.settled = fsx.Settled(path)
	d.mu.Lock()
	was, skipped := d.broken[slug]
	d.mu.Unlock()
	if skipped && now.settled && was.settled && was.same(now) && time.Since(was.seen) < brokenWait {
		return nil
	}
	store, err := d.boards.Open(slug)
	switch {
	case err == nil:
		if skipped {
			d.mu.Lock()
			delete(d.broken, slug)
			d.mu.Unlock()
			log.Info().Str("board", slug).Msg("Unreadable board is readable again and reopened")
		}
		return store
	case errors.Is(err, board.ErrNoBoard):
		return nil
	}
	if !skipped || !was.same(now) {
		log.Warn().Str("path", path).Msgf(brokenLine, slug, strings.TrimSuffix(err.Error(), "."))
	}
	d.mu.Lock()
	d.broken[slug] = now
	d.mu.Unlock()
	return nil
}

// Maximum time Stop waits for running attempts of a profile to settle.
const stopWait = 30 * time.Second

// Stop cancels all active attempts for a profile and waits for them to finish before the profile directory moves or is deleted.
func (d *Dispatcher) Stop(profile string) error {
	held := d.held(profile)
	for _, a := range held {
		a.stop(board.Ending{Outcome: board.OutcomeReclaimed, Error: movedWords}, movedWords)
	}
	deadline := time.NewTimer(stopWait)
	defer deadline.Stop()
	for _, a := range held {
		select {
		case <-a.done:
		case <-deadline.C:
			log.Warn().Str("profile", profile).Msg("Board workers did not stop in time before profile directory change")
			return errors.New(unstoppedWords)
		}
	}
	return nil
}

// Holds returns a user-facing reason if active attempts block moving or deleting the profile, or empty if none are running.
func (d *Dispatcher) Holds(profile string) string {
	held := d.held(profile)
	if len(held) == 0 {
		return ""
	}
	return holdsText(held)
}

// Running reports whether an attempt for the given board and task is active in this dispatcher.
func (d *Dispatcher) Running(slug, task string) bool {
	slug = cmp.Or(slug, d.boards.Current())
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.attempts[key(slug, task)]
	return ok
}

// Presence explains why ready tasks for a profile would wait instead of starting, or returns empty if ready to dispatch.
func (d *Dispatcher) Presence(profile string) string {
	if !d.config.GetBool(kanbanconfig.Enabled) {
		return offWait
	}
	profile = strings.TrimSpace(profile)
	named := profile
	if profile == "" {
		if profile = strings.TrimSpace(d.config.GetString(kanbanconfig.DefaultAssignee)); profile == "" {
			return nobodyWait
		}
		named = strings.TrimSpace(cast.ToString(d.config.Written(kanbanconfig.DefaultAssignee)))
	}
	if why := d.unusable(profile, named); why != "" {
		return why
	}
	if away := profiles.AwayAt(d.config.ProfileDir(profile)); away != nil {
		return away.Error()
	}
	if !d.host.Served(profile) {
		return fmt.Sprintf(unservedWait, named)
	}
	return ""
}

// Presences returns deduplicated wait reasons for ready tasks across the given profiles.
func (d *Dispatcher) Presences(profiles []string) []string {
	var out []string
	asked := map[string]string{}
	for _, profile := range profiles {
		as := strings.TrimSpace(profile)
		if as == "" {
			as = strings.TrimSpace(d.config.GetString(kanbanconfig.DefaultAssignee))
		}
		why, ok := asked[as]
		if !ok {
			why = d.Presence(profile)
			asked[as] = why
		}
		if why != "" && !slices.Contains(out, why) {
			out = append(out, why)
		}
	}
	return out
}

// Thresholds for warning when a board has ready work with no tasks starting.
const (
	stuckPasses = 6
	stuckWarn   = 5 * time.Minute
)

// Stuck returns a warning message if the board has had ready work without starts for at least stuckPasses.
func (d *Dispatcher) Stuck(slug string) string {
	slug = cmp.Or(slug, d.boards.Current())
	d.mu.Lock()
	passes, held := d.stuck[slug], d.withheld[slug]
	d.mu.Unlock()
	if passes < stuckPasses {
		return ""
	}
	return stuckText(slug, passes, held)
}

// stall tracks consecutive passes with eligible ready work that failed to start anything, logging periodically once stuckPasses is reached.
func (d *Dispatcher) stall(slug string, pending bool, result Result) {
	held := heldBack(result)
	d.mu.Lock()
	if !pending || len(result.Started) > 0 {
		delete(d.stuck, slug)
		delete(d.withheld, slug)
		d.mu.Unlock()
		return
	}
	d.stuck[slug]++
	d.withheld[slug] = held
	passes := d.stuck[slug]
	warn := passes >= stuckPasses && time.Since(d.warned[slug]) >= stuckWarn
	if warn {
		d.warned[slug] = time.Now()
	}
	d.mu.Unlock()
	if warn {
		log.Warn().Msg(stuckText(slug, passes, held))
	}
}

// heldBack summarizes why eligible tasks did not start during a dispatch pass.
func heldBack(result Result) string {
	counts := map[string]int{}
	for _, guarded := range result.Guarded {
		counts[guarded.Reason]++
	}
	if len(result.Capped) > 0 {
		counts["per_profile_cap"] = len(result.Capped)
	}
	if result.RateLimited > 0 {
		counts["rate_limited"] = result.RateLimited
	}
	parts := make([]string, 0, len(counts)+1)
	for _, reason := range slices.Sorted(maps.Keys(counts)) {
		parts = append(parts, fmt.Sprintf("%s=%d", reason, counts[reason]))
	}
	if result.Pressure != "" {
		parts = append(parts, "memory_pressure="+result.Pressure)
	}
	return strings.Join(parts, ", ")
}

// unusable returns a user-facing reason if a profile does not exist locally or is excluded from allowed dispatch profiles.
func (d *Dispatcher) unusable(profile, named string) string {
	if !d.config.Exists(profile) {
		return fmt.Sprintf(missingWait, named)
	}
	if allowed := d.config.GetStringSlice(kanbanconfig.Profiles); len(allowed) > 0 && !slices.Contains(allowed, profile) {
		return fmt.Sprintf(barredWait, named)
	}
	return ""
}

// fallback returns the configured default assignee profile if valid and allowed, or empty otherwise.
func (d *Dispatcher) fallback() string {
	name := strings.TrimSpace(d.config.GetString(kanbanconfig.DefaultAssignee))
	if name == "" || d.unusable(name, name) != "" {
		return ""
	}
	return name
}

// key formats the attempt map key for a board and task.
func key(slug, task string) string { return slug + "/" + task }

// held returns all active attempts for a profile, sorted by key.
func (d *Dispatcher) held(profile string) []*attempt {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []*attempt
	for _, a := range d.attempts {
		if a.task.Assignee == profile {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(x, y *attempt) int { return strings.Compare(x.key, y.key) })
	return out
}

// forget removes a finished attempt from the active map, cancels its context, and closes its done channel.
func (d *Dispatcher) forget(a *attempt) {
	d.mu.Lock()
	if d.attempts[a.key] == a {
		delete(d.attempts, a.key)
	}
	d.mu.Unlock()
	a.cancel()
	close(a.done)
}

// settle records a task run ending on the board, updates pass tallies, and appends an entry to the task log.
func (d *Dispatcher) settle(ctx context.Context, store *board.Store, task board.Task, run board.Run,
	ending board.Ending) (board.Settled, bool) {
	ending.Run = run.ID
	if ending.Limit <= 0 {
		ending.Limit = d.config.GetInt(kanbanconfig.FailureLimit)
	}
	settled, err := store.Settle(ctx, task.ID, ending)
	if err != nil {
		if _, refused := errors.AsType[*board.Refusal](err); refused {
			log.Debug().Str("board", store.Slug()).Str("task", task.ID).Int64("run", run.ID).Err(err).
				Msg("Skipped settling attempt because its run already closed")
		} else {
			log.Warn().Str("board", store.Slug()).Str("task", task.ID).Int64("run", run.ID).Err(err).
				Msg("Failed to settle task attempt")
		}
		return board.Settled{}, false
	}
	d.count(store.Slug(), task.ID, ending.Outcome, settled)
	outcome := ending.Outcome
	if settled.GaveUp {
		outcome = board.OutcomeGaveUp
	}
	logged(store, task.ID, fmt.Sprintf("Settled as %s, returning task to %s: %s", outcome, settled.Status, ending.Error))
	log.Info().Str("board", store.Slug()).Str("task", task.ID).Int64("run", run.ID).Str("outcome", outcome).Str("status", settled.Status).
		Int("failures", settled.Failures).Msg("Settled board task attempt")
	return settled, true
}

// spoken appends the worker's last reply line to crash endings for diagnostics without altering non-crash failure guards.
func spoken(ending board.Ending, reply string) board.Ending {
	output := lastWords(reply)
	if ending.Outcome != board.OutcomeCrashed || output == "" {
		return ending
	}
	ending.Error = withOutput(ending.Error, output)
	ending.Detail = maps.Clone(ending.Detail)
	if ending.Detail == nil {
		ending.Detail = map[string]any{}
	}
	ending.Detail["worker_output"] = output
	return ending
}

// lastReply returns the last non-empty assistant message text from the session store, or empty if unavailable.
func (d *Dispatcher) lastReply(ctx context.Context, profile, session string) string {
	if session == "" {
		return ""
	}
	store, err := d.host.Store(d.boards.Settings(profile))
	if err != nil {
		return ""
	}
	messages, err := store.Messages(ctx, session, sessions.Model)
	if err != nil {
		return ""
	}
	for _, said := range slices.Backward(messages) {
		if said.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && strings.TrimSpace(said.GetText()) != "" {
			return said.GetText()
		}
	}
	return ""
}

// staled fires the BoardWorkerStale hook for the task's assignee.
func (d *Dispatcher) staled(ctx context.Context, store *board.Store, task board.Task, run board.Run, session string, stale bool,
	settled board.Settled) {
	d.boards.Fire(ctx, task.Assignee, task.ID, hooks.BoardWorkerStale{Board: hooks.Board{Board: store.Slug(), Task: task.ID,
		Profile: d.boards.Settings(task.Assignee).Profile()}, Assignee: task.Assignee, Run: run.ID, Session: session, Stale: stale,
		Retry: settled.Status})
}

// tally accumulates settled attempt counts and task IDs between dispatch passes.
type tally struct {
	reclaimed, interrupted, crashed, timedOut, stale, gaveUp, rateLimited int
	// Task IDs grouped by counted outcome (using gave_up when tripped) in settlement order.
	ended map[string][]string
}

// count increments the board's settlement tally for the next dispatch pass.
func (d *Dispatcher) count(slug, task, outcome string, settled board.Settled) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t := d.settled[slug]
	if t == nil {
		t = &tally{ended: map[string][]string{}}
		d.settled[slug] = t
	}
	counted := outcome
	switch {
	case settled.GaveUp:
		t.gaveUp++
		counted = board.OutcomeGaveUp
	case outcome == board.OutcomeReclaimed:
		t.reclaimed++
	case outcome == board.OutcomeInterrupted:
		t.interrupted++
	case outcome == board.OutcomeCrashed:
		t.crashed++
	case outcome == board.OutcomeTimedOut:
		t.timedOut++
	case outcome == board.OutcomeStale:
		t.stale++
	case outcome == board.OutcomeRateLimited:
		t.rateLimited++
	default:
		return
	}
	t.ended[counted] = append(t.ended[counted], task)
}

// drain merges settled attempt counts and task IDs into result, clearing them unless dry is true.
func (d *Dispatcher) drain(slug string, result *Result, dry bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t := d.settled[slug]
	if t == nil {
		return
	}
	if !dry {
		delete(d.settled, slug)
	}
	result.Reclaimed += t.reclaimed
	result.Interrupted += t.interrupted
	result.Crashed += t.crashed
	result.TimedOut += t.timedOut
	result.Stale += t.stale
	result.GaveUp += t.gaveUp
	result.RateLimited += t.rateLimited
	if len(t.ended) > 0 && result.Ended == nil {
		result.Ended = map[string][]string{}
	}
	for outcome, tasks := range t.ended {
		result.Ended[outcome] = append(result.Ended[outcome], tasks...)
	}
}

// crash records a counted crash prefix and timestamp for systemic failure detection.
type crash struct {
	print string
	at    time.Time
}

// Threshold and normalized prefix length used to detect systemic crashes sharing the same cause.
const (
	systemicCrashes = 3
	printLength     = 80
)

// fingerprint normalizes the leading crash text so crashes from the same cause share a key. Each run of ASCII digits becomes one '#'.
func fingerprint(words string) string {
	text := strings.ToLower(strs.Head(words, printLength))
	var b strings.Builder
	b.Grow(len(text))
	for i := range len(text) {
		switch {
		case !digit(text[i]):
			b.WriteByte(text[i])
		case i == 0 || !digit(text[i-1]):
			b.WriteByte('#')
		}
	}
	return strings.TrimSpace(b.String())
}

// digit reports whether c is an ASCII digit.
func digit(c byte) bool { return '0' <= c && c <= '9' }

// systemic records counted crashes and reports whether each reached systemicCrashes within one dispatch window.
func (d *Dispatcher) systemic(slug string, failures ...string) []bool {
	window := max(d.config.GetDuration(kanbanconfig.Interval), time.Second)
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	var kept []crash
	for _, c := range d.crashes[slug] {
		if now.Sub(c.at) < window {
			kept = append(kept, c)
		}
	}
	for _, failure := range failures {
		kept = append(kept, crash{print: fingerprint(failure), at: now})
	}
	if len(kept) == 0 {
		delete(d.crashes, slug)
	} else {
		d.crashes[slug] = kept
	}
	counts := map[string]int{}
	for _, c := range kept {
		counts[c.print]++
	}
	out := make([]bool, len(failures))
	for i, failure := range failures {
		out[i] = counts[fingerprint(failure)] >= systemicCrashes
	}
	return out
}
