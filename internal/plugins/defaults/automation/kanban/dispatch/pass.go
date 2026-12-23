package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Result summarizes the actions and skipped tasks from a dispatch pass.
type Result struct {
	// Settlement and transition counts since the previous pass.
	Reclaimed, Promoted, Woke, Reconciled, Interrupted, Crashed, TimedOut, Stale, GaveUp, RateLimited int
	// Task IDs settled since the last pass, grouped by counted outcome (gave_up when tripped) in settlement order.
	Ended map[string][]string
	// Tasks started during the pass (or eligible to start in dry-run mode).
	Started []Started
	// Ready tasks without an assignee or assigned to a non-spawnable profile.
	Unassigned, Nonspawnable []string
	// Unassigned ready tasks routed to the configured default assignee.
	Defaulted []string
	// Tasks deferred by per-profile concurrency limits or respawn guards.
	Capped  []Capped
	Guarded []Guarded
	// True when another process held the board pass lock.
	Waited bool
	// Memory pressure level that restricted task starts, or empty when unrestricted.
	Pressure string
}

// Started records a task launched during a dispatch pass.
type Started struct{ Task, Assignee, Workspace string }

// Capped records a task skipped because its assignee reached the per-profile concurrency limit.
type Capped struct {
	Task, Assignee string
	Running        int
}

// Guarded records a task held back by a respawn guard.
type Guarded struct{ Task, Reason string }

// Pass runs one dispatch pass over the board. A dry run reports eligible tasks without starting them. A positive starts caps the
// tasks started, and a positive limit replaces the Failure limit setting for the attempts this pass settles and the tasks it promotes.
func (d *Dispatcher) Pass(ctx context.Context, slug string, dry bool, starts, limit int) (Result, error) {
	store, err := d.boards.Open(slug)
	if err != nil {
		return Result{}, err
	}
	return d.over(ctx, store, dry, starts, limit)
}

// Outcome returns "waited", "ok", or "idle" for hook payloads.
func (r Result) Outcome() string {
	switch {
	case r.Waited:
		return "waited"
	case r.Reclaimed+r.Promoted+r.Woke+r.Reconciled+r.Interrupted+r.Crashed+r.TimedOut+r.Stale+r.GaveUp+r.RateLimited > 0,
		len(r.Started)+len(r.Unassigned)+len(r.Nonspawnable)+len(r.Defaulted)+len(r.Capped)+len(r.Guarded) > 0:
		return "ok"
	}
	return "idle"
}

// fields converts the pass result into the snake-case map sent to dispatch hooks.
func (r Result) fields() map[string]any {
	started := make([]map[string]any, len(r.Started))
	for i, s := range r.Started {
		started[i] = map[string]any{"task": s.Task, "assignee": s.Assignee, "workspace": s.Workspace}
	}
	capped := make([]map[string]any, len(r.Capped))
	for i, c := range r.Capped {
		capped[i] = map[string]any{"task": c.Task, "assignee": c.Assignee, "running": c.Running}
	}
	guarded := make([]map[string]any, len(r.Guarded))
	for i, g := range r.Guarded {
		guarded[i] = map[string]any{"task": g.Task, "reason": g.Reason}
	}
	return map[string]any{"reclaimed": r.Reclaimed, "promoted": r.Promoted, "woke": r.Woke, "reconciled": r.Reconciled,
		"interrupted": r.Interrupted, "crashed": strs.List(r.Ended[board.OutcomeCrashed]),
		"timed_out": strs.List(r.Ended[board.OutcomeTimedOut]), "stale": strs.List(r.Ended[board.OutcomeStale]),
		"gave_up": strs.List(r.Ended[board.OutcomeGaveUp]), "rate_limited": strs.List(r.Ended[board.OutcomeRateLimited]),
		"started": started, "unassigned": strs.List(r.Unassigned), "nonspawnable": strs.List(r.Nonspawnable),
		"defaulted": strs.List(r.Defaulted), "capped": capped, "guarded": guarded, "waited": r.Waited, "pressure": r.Pressure}
}

// Maximum wait for the cross-process board pass lock.
const passWait = 10 * time.Second

// over runs one pass under the board pass lock, emits dispatch hooks, and kicks off background triage splitting and stall tracking.
func (d *Dispatcher) over(ctx context.Context, store *board.Store, dry bool, starts, limit int) (Result, error) {
	slug := store.Slug()
	release, err := fsx.Lock(ctx, filepath.Join(store.Folder(), "pass.lock"), passWait)
	if err != nil {
		if _, waited := errors.AsType[*fsx.TimeoutError](err); waited {
			result := Result{Waited: true}
			d.dispatched(ctx, slug, dry, result)
			return result, nil
		}
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return Result{}, lockWords(slug, err)
	}
	var result Result
	var pending bool
	func() {
		defer release()
		defer func() {
			if p := recover(); p != nil {
				log.Error().Str("board", slug).Str("error", fmt.Sprint(p)).Msg("Dispatcher panicked during board pass")
				err = failedWords(slug, p)
			}
		}()
		result, pending, err = d.pass(ctx, store, dry, starts, limit)
	}()
	if err != nil {
		return result, err
	}
	d.dispatched(ctx, slug, dry, result)
	if dry {
		return result, nil
	}
	if len(result.Started) > 0 {
		log.Info().Str("board", slug).Int("started", len(result.Started)).Int("reclaimed", result.Reclaimed).Int("crashed", result.Crashed).
			Int("timed_out", result.TimedOut).Int("promoted", result.Promoted).Int("gave_up", result.GaveUp).Msg("Started board tasks")
	}
	d.split(store)
	d.stall(slug, pending, result)
	return result, nil
}

// pass executes the ordered stages of one board pass and reports whether eligible lane work remained unstarted.
func (d *Dispatcher) pass(ctx context.Context, store *board.Store, dry bool, starts, limit int) (Result, bool, error) {
	var result Result
	if limit <= 0 {
		limit = d.config.GetInt(kanbanconfig.FailureLimit)
	}
	if err := d.reap(ctx, store, limit); err != nil {
		return result, false, err
	}
	if d.config.GetBool(kanbanconfig.Reconcile) {
		reconciled, err := store.Reconcile(ctx)
		result.Reconciled = reconciled
		if err != nil {
			return result, false, err
		}
	}
	woke, err := store.Wake(ctx)
	if err != nil {
		return result, false, err
	}
	result.Woke = woke
	promoted, err := store.Recompute(ctx, limit)
	if err != nil {
		return result, false, err
	}
	result.Promoted = promoted
	d.tidy(ctx, store)
	plan, err := d.plan(ctx, store.Slug(), starts, &result)
	if err != nil {
		return result, false, err
	}
	plan.limit = limit
	pending, err := d.lanes(ctx, store, plan, &result, dry)
	if err != nil {
		return result, false, err
	}
	d.drain(store.Slug(), &result, dry)
	return result, pending, nil
}

// lockOf returns the per-task lock file path used to guard claim and settlement.
func lockOf(store *board.Store, task string) string {
	return filepath.Join(store.Folder(), "attempts", task+".lock")
}

// reap settles running tasks with a dead worker process or a lapsed hand claim, using per-task attempt locks to coordinate across icebath
// instances, and books counted failures against limit.
func (d *Dispatcher) reap(ctx context.Context, store *board.Store, limit int) error {
	held, err := store.Held(ctx)
	if err != nil {
		return err
	}
	type dead struct {
		task   board.Task
		run    board.Run
		ending board.Ending
	}
	var found []dead
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	for _, task := range held {
		if task.Run == 0 || d.Running(store.Slug(), task.ID) || store.Alive(task.ID) {
			continue
		}
		release, free, err := fsx.TryLock(lockOf(store, task.ID))
		if err != nil || !free {
			continue
		}
		releases = append(releases, release)
		run, err := store.Run(ctx, task.Run)
		if err != nil {
			log.Warn().Str("board", store.Slug()).Str("task", task.ID).Int64("run", task.Run).Err(err).
				Msg("Failed to read run for task with missing worker")
			continue
		}
		if run.Lease > 0 {
			// A hand claim stays with its holder until its lease runs out, then the task is released as a failed attempt.
			if time.Now().Before(run.Expires) {
				continue
			}
			found = append(found, dead{task: task, run: run, ending: board.Ending{Outcome: board.OutcomeReclaimed, Error: lapsedWords(run),
				Counts: true, Lapsed: true, Limit: limit, Detail: map[string]any{"stale_lock": run.Claim, "claim_expires": run.Expires.Unix(),
					"last_heartbeat_at": heartbeatOf(run)}}})
			continue
		}
		ending := board.Ending{Outcome: board.OutcomeInterrupted, Error: deadWords, Limit: limit}
		if run.Resumes >= d.boards.Settings(task.Assignee).GetInt(kanbanconfig.Recovery) {
			ending.Outcome, ending.Counts = board.OutcomeCrashed, true
		}
		found = append(found, dead{task: task, run: run, ending: ending})
	}
	var crashed []string
	for _, f := range found {
		if f.ending.Outcome == board.OutcomeCrashed {
			crashed = append(crashed, f.ending.Error)
		}
	}
	systemic := d.systemic(store.Slug(), crashed...)
	for _, f := range found {
		if f.ending.Outcome == board.OutcomeCrashed {
			if systemic[0] {
				f.ending.Limit, f.ending.Trip = 1, true
			}
			systemic = systemic[1:]
			f.ending = spoken(f.ending, d.lastReply(ctx, f.task.Assignee, f.run.Session))
		}
		if settled, ok := d.settle(ctx, store, f.task, f.run, f.ending); ok {
			d.staled(ctx, store, f.task, f.run, f.run.Session, false, settled)
		}
	}
	return nil
}

// Minimum interval between retention sweeps of finished task subscriptions.
const tidyEvery = time.Hour

// tidy checkpoints the board WAL and periodically purges expired subscriptions for finished or blocked tasks.
func (d *Dispatcher) tidy(ctx context.Context, store *board.Store) {
	store.Checkpoint(ctx)
	slug := store.Slug()
	d.mu.Lock()
	due := time.Since(d.tidied[slug]) >= tidyEvery
	if due {
		d.tidied[slug] = time.Now()
	}
	d.mu.Unlock()
	if !due {
		return
	}
	purged, err := store.Purge(ctx, d.config.GetDuration(kanbanconfig.Retention))
	switch {
	case err != nil:
		log.Warn().Str("board", slug).Err(err).Msg("Failed to purge expired subscriptions for finished tasks")
	case purged > 0:
		log.Info().Str("board", slug).Int("subscriptions", purged).Msg("Purged expired subscriptions for finished tasks")
	}
}

// budget bounds task starts within a dispatch pass.
type budget struct {
	// Remaining starts in this pass, where 0 stops starts and a negative count is uncapped.
	left int
	// True when memory pressure reduced available starts to zero.
	pressed bool
	// Per-profile concurrency cap (0 is uncapped) and active counts across all boards.
	perProfile int
	running    map[string]int
	// Consecutive failure limit for the attempts this pass settles while starting tasks.
	limit int
}

// lower clamps remaining starts to at most most.
func (b *budget) lower(most int) {
	if b.left < 0 || b.left > most {
		b.left = most
	}
}

// Memory-based worker concurrency sizing defaults (in MiB per worker).
const (
	workerMiB = 512
	leastCap  = 2
	mostCap   = 8
)

// Host memory pressure levels.
const (
	pressureOK       = "ok"
	pressureElevated = "elevated"
	pressureCritical = "critical"
	pressureUnknown  = "unknown"
)

// Minimum free-memory byte thresholds for critical and elevated pressure.
const (
	criticalFloor = 64 << 20
	elevatedFloor = 128 << 20
)

// pressure classifies host memory availability into critical, elevated, ok, or unknown.
func pressure(memory proc.Memory, known bool) string {
	switch {
	case !known || memory.Total <= 0:
		return pressureUnknown
	case memory.Available < criticalFloor || memory.Available*10 < memory.Total:
		return pressureCritical
	case memory.Available < elevatedFloor || memory.Available*5 < memory.Total:
		return pressureElevated
	}
	return pressureOK
}

// plan computes the start budget for a pass from flags, config limits, running tasks, and host memory pressure.
func (d *Dispatcher) plan(ctx context.Context, slug string, starts int, result *Result) (*budget, error) {
	running, total, err := d.boards.Running(ctx)
	if err != nil {
		return nil, err
	}
	plan := &budget{left: -1, perProfile: d.config.GetInt(kanbanconfig.PerProfile), running: running}
	if most := cmp.Or(max(starts, 0), d.config.GetInt(kanbanconfig.MaxSpawn)); most > 0 {
		plan.left = most
	}
	memory, known := proc.ReadMemory()
	most, derived := d.config.GetInt(kanbanconfig.MaxInProgress), 0
	if most <= 0 && known && memory.Total > 0 {
		derived = min(max(int(memory.Total>>20)/workerMiB, leastCap), mostCap)
		most = derived
	}
	d.sized(derived)
	if most > 0 {
		plan.lower(max(most-total, 0))
	}
	switch pressure(memory, known) {
	case pressureCritical:
		if plan.left != 0 {
			plan.pressed, result.Pressure = true, pressureCritical
		}
		plan.left = 0
	case pressureElevated:
		if plan.left < 0 || plan.left > 1 {
			plan.left, result.Pressure = 1, pressureElevated
		}
	}
	d.pressured(slug, result.Pressure)
	return plan, nil
}

// pressured logs memory pressure warnings only when a board's pressure level changes.
func (d *Dispatcher) pressured(slug, level string) {
	d.mu.Lock()
	was := d.pressure[slug]
	if d.pressure == nil {
		d.pressure = map[string]string{}
	}
	d.pressure[slug] = level
	d.mu.Unlock()
	if level == was {
		return
	}
	switch level {
	case pressureCritical:
		log.Warn().Msgf(criticalLine, slug)
	case pressureElevated:
		log.Warn().Msgf(elevatedLine, slug)
	}
}

// sized updates the memory-derived concurrency cap and logs changes after initial startup.
func (d *Dispatcher) sized(most int) {
	d.mu.Lock()
	was := d.derived
	d.derived = most
	d.mu.Unlock()
	if was > 0 && most > 0 && most != was {
		log.Info().Msgf(resizedLine, most, was)
	}
}

// lanes dispatches eligible ready tasks and then review tasks within budget, reserving one slot for review when review work is ready.
func (d *Dispatcher) lanes(ctx context.Context, store *board.Store, plan *budget, result *Result, dry bool) (bool, error) {
	ready, err := store.Lane(ctx, board.Ready)
	if err != nil {
		return false, err
	}
	var review []board.Task
	if d.config.GetBool(kanbanconfig.Review) {
		if review, err = store.Lane(ctx, board.Review); err != nil {
			return false, err
		}
	}
	fallback := d.fallback()
	pending := plan.pressed && (d.waiting(ready, fallback) || d.waiting(review, ""))
	readyLeft := plan.left
	if plan.left > 0 && d.reviewable(ctx, store, review, plan) {
		readyLeft = plan.left - 1
	}
	started := 0
	for _, task := range ready {
		if readyLeft >= 0 && started >= readyLeft {
			break
		}
		if task.Assignee == "" {
			if fallback == "" {
				result.Unassigned = append(result.Unassigned, task.ID)
				continue
			}
			if !dry {
				if _, err := store.Assign(ctx, task.ID, fallback, dispatcher, kanbanconfig.DefaultAssignee); err != nil {
					if _, refused := errors.AsType[*board.Refusal](err); refused {
						// The task changed concurrently, so the next pass takes it.
						log.Debug().Str("board", store.Slug()).Str("task", task.ID).Err(err).
							Msg("Unassigned ready task changed before default assignee could be set")
						continue
					}
					log.Warn().Str("board", store.Slug()).Str("task", task.ID).Str("profile", fallback).Err(err).
						Msg("Failed to assign ready task to default profile")
					result.Unassigned = append(result.Unassigned, task.ID)
					continue
				}
			}
			task.Assignee = fallback
			result.Defaulted = append(result.Defaulted, task.ID)
		}
		began, passed := d.consider(ctx, store, task, board.Ready, plan, result, dry)
		pending = pending || passed
		if began {
			started++
		}
	}
	for _, task := range review {
		if plan.left >= 0 && started >= plan.left {
			break
		}
		if task.Assignee == "" {
			result.Unassigned = append(result.Unassigned, task.ID)
			continue
		}
		began, passed := d.consider(ctx, store, task, board.Review, plan, result, dry)
		pending = pending || passed
		if began {
			started++
		}
	}
	return pending, nil
}

// consider checks profile eligibility, concurrency caps, and respawn guards, then launches the task unless dry is true.
func (d *Dispatcher) consider(ctx context.Context, store *board.Store, task board.Task, lane string, plan *budget, result *Result,
	dry bool) (bool, bool) {
	if d.unusable(task.Assignee, task.Assignee) != "" {
		result.Nonspawnable = append(result.Nonspawnable, task.ID)
		if !dry {
			if err := store.Note(ctx, task.ID, 0, board.EventNonspawnable, map[string]any{"assignee": task.Assignee}, true); err != nil {
				log.Debug().Str("board", store.Slug()).Str("task", task.ID).Err(err).Msg("Failed to record nonspawnable task event")
			}
		}
		return false, false
	}
	// Leave paused profiles' tasks queued until the pause is lifted.
	if !d.host.Starts(task.Assignee) {
		return false, false
	}
	if running := plan.running[task.Assignee]; plan.perProfile > 0 && running >= plan.perProfile {
		result.Capped = append(result.Capped, Capped{Task: task.ID, Assignee: task.Assignee, Running: running})
		return false, false
	}
	reason, err := store.Guard(ctx, task.ID, lane, d.config.GetDuration(kanbanconfig.Cooldown))
	if err != nil {
		log.Warn().Str("board", store.Slug()).Str("task", task.ID).Err(err).Msg("Failed to evaluate respawn guard for task")
		return false, false
	}
	if reason != "" {
		result.Guarded = append(result.Guarded, Guarded{Task: task.ID, Reason: reason})
		if !dry {
			if err := store.Note(ctx, task.ID, 0, board.EventGuarded, map[string]any{"reason": reason}, true); err != nil {
				log.Debug().Str("board", store.Slug()).Str("task", task.ID).Err(err).Msg("Failed to record guarded task event")
			}
		}
		return false, false
	}
	// A task a chat sender wrote waits while that sender may not write in the chat they wrote it from.
	if why := d.refused(ctx, task); why != "" {
		result.Guarded = append(result.Guarded, Guarded{Task: task.ID, Reason: why})
		if !dry {
			if err := store.Note(ctx, task.ID, 0, board.EventGuarded, map[string]any{"reason": why}, true); err != nil {
				log.Debug().Str("board", store.Slug()).Str("task", task.ID).Err(err).Msg("Failed to record held task event")
			}
		}
		return false, false
	}
	workspace := task.Workspace.Path
	if !dry {
		prepared, ok := d.start(ctx, store, task, plan.limit)
		if !ok {
			return false, true
		}
		workspace = prepared.Path
	}
	result.Started = append(result.Started, Started{Task: task.ID, Assignee: task.Assignee, Workspace: workspace})
	plan.running[task.Assignee]++
	return true, true
}

// reviewable reports whether any review-lane task passes all checks so a pass slot should be reserved for review.
func (d *Dispatcher) reviewable(ctx context.Context, store *board.Store, review []board.Task, plan *budget) bool {
	for _, task := range review {
		if task.Assignee == "" || d.unusable(task.Assignee, task.Assignee) != "" || !d.host.Starts(task.Assignee) {
			continue
		}
		if plan.perProfile > 0 && plan.running[task.Assignee] >= plan.perProfile {
			continue
		}
		if reason, err := store.Guard(ctx, task.ID, board.Review, d.config.GetDuration(kanbanconfig.Cooldown)); err == nil && reason == "" {
			return true
		}
	}
	return false
}

// waiting reports whether any task in the lane has an eligible local assignee (or fallback) that can start work.
func (d *Dispatcher) waiting(lane []board.Task, fallback string) bool {
	for _, task := range lane {
		assignee := cmp.Or(task.Assignee, fallback)
		if assignee != "" && d.unusable(assignee, assignee) == "" && d.host.Starts(assignee) {
			return true
		}
	}
	return false
}

// refused checks whether task's chat sender lost permission to start work from task.Session, returning "" if permitted or local.
// Checks both the creating profile and the assigned profile since either may own the originating session.
func (d *Dispatcher) refused(ctx context.Context, task board.Task) string {
	if task.By == (tools.Author{}) || task.Session == "" || d.host == nil {
		return ""
	}
	asked := map[string]bool{}
	for _, profile := range []string{task.CreatedBy, task.Assignee} {
		if profile == "" || asked[profile] || !d.config.Exists(profile) {
			continue
		}
		asked[profile] = true
		if why := d.host.Refuses(ctx, d.config.In(profile), task.Session, task.By); why != "" {
			return why
		}
	}
	return ""
}

// start acquires the attempt lock, claims the task, prepares its workspace and skills, and launches the background worker. A start that
// fails settles against limit.
func (d *Dispatcher) start(ctx context.Context, store *board.Store, task board.Task, limit int) (board.Workspace, bool) {
	release, free, err := fsx.TryLock(lockOf(store, task.ID))
	if err != nil {
		log.Warn().Str("board", store.Slug()).Str("task", task.ID).Err(err).
			Msg("Failed to acquire attempt lock for task, leaving queued")
		return board.Workspace{}, false
	}
	if !free {
		return board.Workspace{}, false
	}
	handed := false
	defer func() {
		if !handed {
			release()
		}
	}()
	run, err := store.Claim(ctx, task.ID, board.Owner())
	if err != nil {
		if _, refused := errors.AsType[*board.Refusal](err); !refused && !errors.Is(err, board.ErrClaimed) {
			log.Warn().Str("board", store.Slug()).Str("task", task.ID).Err(err).Msg("Failed to claim task")
		}
		return board.Workspace{}, false
	}
	claimed, err := store.Task(ctx, task.ID)
	switch {
	case err != nil:
		d.settle(ctx, store, task, run, board.Ending{Outcome: board.OutcomeSpawnFailed, Error: err.Error(), Infrastructure: true, Limit: limit})
		return board.Workspace{}, false
	case claimed.Status != board.Running || claimed.Run != run.ID:
		// Another actor closed the run immediately after claim, so nothing is left to settle.
		return board.Workspace{}, false
	case run.Profile != task.Assignee:
		d.settle(ctx, store, claimed, run, board.Ending{Outcome: board.OutcomeReclaimed, Error: reassignedWords, Limit: limit})
		return board.Workspace{}, false
	}
	// Reload claimed task state so overrides modified since the lane query take effect.
	task = claimed
	workspace, err := store.Prepare(ctx, task)
	if err != nil {
		d.settle(ctx, store, task, run, board.Ending{Outcome: board.OutcomeSpawnFailed, Error: workspaceWords(err), Counts: true, Limit: limit})
		return board.Workspace{}, false
	}
	task.Workspace = workspace
	skills := slices.Clone(task.Skills)
	if run.Lane == board.Review && !slices.Contains(skills, reviewSkill) {
		skills = append(skills, reviewSkill)
	}
	cfg := d.boards.Settings(task.Assignee)
	if missing := d.missing(cfg, workspace.Path, skills); len(missing) > 0 {
		d.settle(ctx, store, task, run, board.Ending{Outcome: board.OutcomeSpawnFailed, Error: skillsWords(missing, task.Assignee),
			Counts: true, Limit: limit})
		return board.Workspace{}, false
	}
	// Refuse before a worker exists when the assignee's turn would have no model, with the reason in the task's worker log.
	refusal, err := d.preflight(cfg, store.Slug(), task)
	switch {
	case err != nil:
		log.Warn().Str("board", store.Slug()).Str("task", task.ID).Str("profile", task.Assignee).Err(err).
			Msg("Deferred task start because the assignee's settings could not be loaded")
		d.settle(ctx, store, task, run, board.Ending{Outcome: board.OutcomeSpawnFailed, Error: err.Error(), Infrastructure: true, Limit: limit})
		return board.Workspace{}, false
	case refusal != "":
		logged(store, task.ID, "Kanban worker refused: "+refusal)
		d.settle(ctx, store, task, run, board.Ending{Outcome: board.OutcomeSpawnFailed, Error: refusal, Counts: true, Limit: limit})
		return board.Workspace{}, false
	}
	a := d.begin(store, task, run, skills, cfg)
	d.mu.Lock()
	d.attempts[a.key] = a
	d.mu.Unlock()
	handed = true
	d.host.Go(task.Assignee, func(context.Context) {
		defer d.forget(a)
		defer release()
		a.work()
	})
	return workspace, true
}

// missing returns any requested skill names not loadable by the profile on the board platform in folder.
func (d *Dispatcher) missing(cfg *config.Config, folder string, names []string) []string {
	if len(names) == 0 {
		return nil
	}
	scope := d.skills.Scope(cfg, folder)
	scope.Platform = board.Source
	have := map[string]bool{}
	for _, entry := range scope.Loadable(false) {
		have[strings.ToLower(entry.Name)] = true
		if entry.Load != "" {
			have[strings.ToLower(entry.Load)] = true
		}
	}
	var out []string
	for _, name := range names {
		if !have[strings.ToLower(strings.TrimSpace(name))] {
			out = append(out, name)
		}
	}
	return out
}

// split asynchronously decomposes eligible triage tasks on the planner's helper model under the board's triage lock.
func (d *Dispatcher) split(store *board.Store) {
	if !d.config.GetBool(kanbanconfig.Decompose) {
		return
	}
	// Use the configured planner profile if present locally, otherwise fall back to the default profile.
	planner := strings.TrimSpace(d.config.GetString(kanbanconfig.Planner))
	if !d.config.Exists(planner) {
		planner = profile.Default
	}
	if !d.host.Starts(planner) || !d.plans.Ready(d.boards.Settings(planner), kanbanconfig.DecomposeTask) {
		return
	}
	release, free, err := fsx.TryLock(filepath.Join(store.Folder(), "triage.lock"))
	if err != nil {
		log.Debug().Str("board", store.Slug()).Err(err).Msg("Failed to acquire triage lock for auto-decomposition")
		return
	}
	if !free {
		return
	}
	most := max(d.config.GetInt(kanbanconfig.DecomposePerPass), 1)
	slug := store.Slug()
	d.host.Go(planner, func(ctx context.Context) {
		defer release()
		pending, err := d.plans.Pending(ctx, store, "")
		if err != nil {
			log.Debug().Str("board", slug).Err(err).Msg("Failed to list pending triage tasks for auto-decomposition")
			return
		}
		split := 0
		for _, id := range pending {
			if split >= most || ctx.Err() != nil {
				return
			}
			// Imported tasks with unmapped remote paths wait for an operator to assign a local workspace.
			if parked, err := store.Parked(ctx, id); err != nil || parked {
				continue
			}
			split++
			outcome, ok := d.decompose(ctx, store, id)
			switch {
			case !ok:
			case !outcome.OK:
				log.Debug().Msgf(skipLine, slug, id, outcome.Reason)
			case len(outcome.Children) > 0:
				log.Info().Msgf(splitLine, slug, id, len(outcome.Children))
			default:
				log.Info().Msgf(singleLine, slug, id)
			}
		}
	})
}

// decompose runs triage decomposition for one task, catching panics so a helper failure does not crash the process.
func (d *Dispatcher) decompose(ctx context.Context, store *board.Store, id string) (outcome triage.Outcome, ok bool) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("board", store.Slug()).Str("task", id).Str("error", fmt.Sprint(p)).
				Msg("Dispatcher panicked while decomposing triage task")
			outcome, ok = triage.Outcome{}, false
		}
	}()
	return d.plans.Decompose(ctx, store, id, decomposer), true
}

// dispatched emits the BoardDispatched hook using shared board settings.
func (d *Dispatcher) dispatched(ctx context.Context, slug string, dry bool, result Result) {
	d.boards.Fire(ctx, "", "", hooks.BoardDispatched{Board: slug, Profile: d.boards.Settings("").Profile(), DryRun: dry,
		Outcome: result.Outcome(), Result: result.fields()})
}
