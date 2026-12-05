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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a pass did, counted as alpha's dispatcher counts a pass
type Result struct {
	// Attempts of the board settled since its last pass by how they ended, and tasks the pass put back, woke and moved on
	Reclaimed, Promoted, Woke, Reconciled, Interrupted, Crashed, TimedOut, Stale, GaveUp, RateLimited int
	// Tasks whose attempts settled since the board's last pass, by the outcome each is counted under above, gave_up for one that tripped,
	// each list in the order they settled
	Ended map[string][]string
	// Tasks started, or that a dry run would start
	Started []Started
	// Ready tasks nobody was given, and tasks of profiles that may run no task here
	Unassigned, Nonspawnable []string
	// Tasks given the default profile
	Defaulted []string
	// Tasks held back by the most one profile runs at once, and by a guard
	Capped  []Capped
	Guarded []Guarded
	// Another icebath was passing over the board, so this pass did nothing
	Waited bool
	// Memory pressure that held starts back, empty when none did
	Pressure string
}

// A task a pass started: its profile and the folder it works in
type Started struct{ Task, Assignee, Workspace string }

// A task held back as its profile runs the most tasks it may at once
type Capped struct {
	Task, Assignee string
	Running        int
}

// A task held back by a guard, and why
type Guarded struct{ Task, Reason string }

// Passes over the board now, starting nothing for a dry run, and at most the starts given when they are above zero, as many as the
// settings allow otherwise
func (d *Dispatcher) Pass(ctx context.Context, slug string, dry bool, starts int) (Result, error) {
	store, err := d.boards.Open(slug)
	if err != nil {
		return Result{}, err
	}
	return d.over(ctx, store, dry, starts)
}

// How a pass went as on_kanban_dispatch_tick tells it: ok, idle or waited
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

// The result as the hooks are told it, its fields in snake case: the tasks whose attempts crashed, timed out, went stale, tripped or were
// held back by a rate limit as lists of their ids, every other way an attempt ended as a count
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

// How long a pass waits for the pass of another icebath over the board before it does nothing this time
const passWait = 10 * time.Second

// One pass over the board under its pass lock, the hooks told what it did once the lock is let go; then, unless it was a dry run, the
// triage tasks split in the background and whether ready work of the board waits on and on. At most the starts given are made when they
// are above zero. A failure of the dispatcher itself in the pass is its error rather than the end of icebath
func (d *Dispatcher) over(ctx context.Context, store *board.Store, dry bool, starts int) (Result, error) {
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
				log.Error().Str("board", slug).Str("error", fmt.Sprint(p)).Msg("The dispatcher failed while it passed over a board")
				err = failedWords(slug, p)
			}
		}()
		result, pending, err = d.pass(ctx, store, dry, starts)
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

// The work of one pass over the board in its order: attempts that died settled, lost tasks put back, scheduled tasks woken, waiting ones
// moved on, the board tidied, then the lanes started within what the starts given, the settings and the memory allow. What it did, and
// whether lane work that passes its checks waited with nothing started
func (d *Dispatcher) pass(ctx context.Context, store *board.Store, dry bool, starts int) (Result, bool, error) {
	var result Result
	if err := d.reap(ctx, store); err != nil {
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
	promoted, err := store.Recompute(ctx, d.config.GetInt(kanbanconfig.FailureLimit))
	if err != nil {
		return result, false, err
	}
	result.Promoted = promoted
	d.tidy(ctx, store)
	plan, err := d.plan(ctx, store.Slug(), starts, &result)
	if err != nil {
		return result, false, err
	}
	pending, err := d.lanes(ctx, store, plan, &result, dry)
	if err != nil {
		return result, false, err
	}
	d.drain(store.Slug(), &result, dry)
	return result, pending, nil
}

// Lock file the attempt that runs the task holds, from before its claim until after its settle
func lockOf(store *board.Store, task string) string {
	return filepath.Join(store.Folder(), "attempts", task+".lock")
}

// Settles the running tasks of the board whose attempt is gone, the icebath that ran it having stopped before it ended: interrupted, to go
// on in the same session, or crashed once the attempts that went on in it reached the retries in place of the profile, with the last
// words the worker wrote in its session. Each is settled holding its lock, so no other icebath settles it too
func (d *Dispatcher) reap(ctx context.Context, store *board.Store) error {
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
				Msg("The run for a task with a missing worker could not be read")
			continue
		}
		ending := board.Ending{Outcome: board.OutcomeInterrupted, Error: deadWords}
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

// Most often the follows of a board's finished tasks are looked at
const tidyEvery = time.Hour

// Passes the board's write-ahead log into its file as often as the board lets it, and drops the follows of tasks done or blocked for longer
// than the settings keep them, at most hourly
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
		log.Warn().Str("board", slug).Err(err).Msg("The follows for a board's finished tasks could not be dropped")
	case purged > 0:
		log.Info().Str("board", slug).Int("follows", purged).Msg("Dropped the follows for long-finished tasks")
	}
}

// Starts a pass may make over a board, and the running tasks that bound them
type budget struct {
	// Starts left, none at zero and no cap below zero
	left int
	// Memory left too little for any start, which the running tasks would have allowed
	pressed bool
	// Most tasks one profile runs at once, no cap at zero, and the running tasks of each profile on every board
	perProfile int
	running    map[string]int
}

// Lowers the starts left to the most given
func (b *budget) lower(most int) {
	if b.left < 0 || b.left > most {
		b.left = most
	}
}

// Memory a running worker is counted to take where no setting caps the running tasks, in MiB, and the fewest and most tasks that cap
// comes to
const (
	workerMiB = 512
	leastCap  = 2
	mostCap   = 8
)

// Memory pressure of this computer as a pass reads it
const (
	pressureOK       = "ok"
	pressureElevated = "elevated"
	pressureCritical = "critical"
	pressureUnknown  = "unknown"
)

// Bytes free for new work under which the memory is critical, and under which it is elevated, whatever share of it all they are
const (
	criticalFloor = 64 << 20
	elevatedFloor = 128 << 20
)

// How pressed the memory is: critical when what is free for new work is under 64 MiB or a tenth of it all, elevated under 128 MiB or a
// fifth, unknown when it can't be read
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

// What the settings and the memory of this computer let the pass over the board start: the starts of one pass over a board, those given
// when they are above zero over the setting's, the running tasks of every board, sized to the memory where no setting caps them, and the
// pressure of the memory, told in the result when it held starts back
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

// Logs that low memory holds back the starts of a board when it begins to, and when it holds them back harder or less hard, not at
// every pass while it lasts. The result of each pass says it either way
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

// sized saves the memory-based cap on running tasks for when no setting sets a cap. The cap is zero when there is no memory-based cap. It
// logs the cap when it changes while icebath runs, such as after a change in the memory this process can use, but not the first cap
func (d *Dispatcher) sized(most int) {
	d.mu.Lock()
	was := d.derived
	d.derived = most
	d.mu.Unlock()
	if was > 0 && most > 0 && most != was {
		log.Info().Msgf(resizedLine, most, was)
	}
}

// Starts the tasks of the ready lane, then of the review lane, within the budget, one start kept for review when a review task would pass
// its checks. Ready tasks nobody was given go to the default profile when it may run them. Whether lane work that passes its checks waited
// with nothing started, held back by memory or failing to start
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
						// The task changed since the lane was read, and the next pass looks at it as it is then
						log.Debug().Str("board", store.Slug()).Str("task", task.ID).Err(err).
							Msg("A ready task nobody was given changed before the default profile took it")
						continue
					}
					log.Warn().Str("board", store.Slug()).Str("task", task.ID).Str("profile", fallback).Err(err).
						Msg("A ready task nobody was given could not be given the default profile")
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

// Starts the task of the lane when its profile may run it here and nothing holds it back: its profile is of this computer and allowed,
// this icebath runs its schedules, the profile runs fewer tasks than it may, and no guard holds the task. Whether it started, and whether it
// passed those checks
func (d *Dispatcher) consider(ctx context.Context, store *board.Store, task board.Task, lane string, plan *budget, result *Result,
	dry bool) (bool, bool) {
	if d.unusable(task.Assignee, task.Assignee) != "" {
		result.Nonspawnable = append(result.Nonspawnable, task.ID)
		if !dry {
			if err := store.Note(ctx, task.ID, 0, board.EventNonspawnable, map[string]any{"assignee": task.Assignee}, true); err != nil {
				log.Debug().Str("board", store.Slug()).Str("task", task.ID).Err(err).Msg("A task no profile here may run was not noted")
			}
		}
		return false, false
	}
	// A task of a profile a stop of icebath holds keeps its lane until the stop is lifted
	if !d.host.Starts(task.Assignee) {
		return false, false
	}
	if running := plan.running[task.Assignee]; plan.perProfile > 0 && running >= plan.perProfile {
		result.Capped = append(result.Capped, Capped{Task: task.ID, Assignee: task.Assignee, Running: running})
		return false, false
	}
	reason, err := store.Guard(ctx, task.ID, lane, d.config.GetDuration(kanbanconfig.Cooldown))
	if err != nil {
		log.Warn().Str("board", store.Slug()).Str("task", task.ID).Err(err).Msg("Whether a task may start now could not be read")
		return false, false
	}
	if reason != "" {
		result.Guarded = append(result.Guarded, Guarded{Task: task.ID, Reason: reason})
		if !dry {
			if err := store.Note(ctx, task.ID, 0, board.EventGuarded, map[string]any{"reason": reason}, true); err != nil {
				log.Debug().Str("board", store.Slug()).Str("task", task.ID).Err(err).Msg("A task held back by a guard was not noted")
			}
		}
		return false, false
	}
	workspace := task.Workspace.Path
	if !dry {
		prepared, ok := d.start(ctx, store, task)
		if !ok {
			return false, true
		}
		workspace = prepared.Path
	}
	result.Started = append(result.Started, Started{Task: task.ID, Assignee: task.Assignee, Workspace: workspace})
	plan.running[task.Assignee]++
	return true, true
}

// Whether a task of the review lane would pass its checks now, so a start of the pass is kept for it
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

// Whether a task of the lane has a profile, its own or the fallback for one nobody was given, that this icebath may start it as
func (d *Dispatcher) waiting(lane []board.Task, fallback string) bool {
	for _, task := range lane {
		assignee := cmp.Or(task.Assignee, fallback)
		if assignee != "" && d.unusable(assignee, assignee) == "" && d.host.Starts(assignee) {
			return true
		}
	}
	return false
}

// Starts an attempt at the task: its lock taken, the task claimed for this icebath and read again as the claim left it, its workspace
// readied and the skills it loads found, then its turns run in the background for the profile, which a rename or a delete of the profile
// waits for. The workspace, and false when the lock is held elsewhere, another took the task first or the start failed, a failure settled
// on the run it opened. A task given to another profile since the lane was read goes back for the next pass to start as that profile
func (d *Dispatcher) start(ctx context.Context, store *board.Store, task board.Task) (board.Workspace, bool) {
	release, free, err := fsx.TryLock(lockOf(store, task.ID))
	if err != nil {
		log.Warn().Str("board", store.Slug()).Str("task", task.ID).Err(err).
			Msg("A task's attempt lock could not be acquired, so the task waits")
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
			log.Warn().Str("board", store.Slug()).Str("task", task.ID).Err(err).Msg("A task could not be claimed")
		}
		return board.Workspace{}, false
	}
	claimed, err := store.Task(ctx, task.ID)
	switch {
	case err != nil:
		d.settle(ctx, store, task, run, board.Ending{Outcome: board.OutcomeSpawnFailed, Error: err.Error(), Infrastructure: true})
		return board.Workspace{}, false
	case claimed.Status != board.Running || claimed.Run != run.ID:
		// Someone else closed the run as soon as it opened, and nothing of it is left to settle
		return board.Workspace{}, false
	case run.Profile != task.Assignee:
		d.settle(ctx, store, claimed, run, board.Ending{Outcome: board.OutcomeReclaimed, Error: reassignedWords})
		return board.Workspace{}, false
	}
	// The task as the claim left it: running under the run, with the model, skills and limits a change since the lane was read gave it
	task = claimed
	workspace, err := store.Prepare(ctx, task)
	if err != nil {
		d.settle(ctx, store, task, run, board.Ending{Outcome: board.OutcomeSpawnFailed, Error: workspaceWords(err), Counts: true})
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
			Counts: true})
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

// Skills of the list the profile can't load in the folder on the board's surface, as cron's check of a job finds them. None when it has
// every one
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

// Splits triage tasks of the board on the helper model of the planner in the background, as many as the settings let one pass, when the
// settings ask it, this icebath runs the schedules of the planner, the planner has a model to split on and no other icebath splits tasks
// of the board now. A task an import parked is left for a person
func (d *Dispatcher) split(store *board.Store) {
	if !d.config.GetBool(kanbanconfig.Decompose) {
		return
	}
	// The helper sessions of a split run as the planner the settings name while it is a profile of this computer, otherwise as the default
	planner := strings.TrimSpace(d.config.GetString(kanbanconfig.Planner))
	if !d.config.Exists(planner) {
		planner = profile.Default
	}
	if !d.host.Starts(planner) || !d.plans.Ready(d.boards.Settings(planner), kanbanconfig.DecomposeTask) {
		return
	}
	release, free, err := fsx.TryLock(filepath.Join(store.Folder(), "triage.lock"))
	if err != nil {
		log.Debug().Str("board", store.Slug()).Err(err).Msg("A board's split lock could not be acquired")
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
			log.Debug().Str("board", slug).Err(err).Msg("A board's triage tasks could not be listed for splitting")
			return
		}
		split := 0
		for _, id := range pending {
			if split >= most || ctx.Err() != nil {
				return
			}
			// A task an import parked waits for a person to point its workspace at a folder of this computer first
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

// Has the helper model split the triage task of the board, the dispatcher its author. false when the split failed in the dispatcher itself,
// which is logged and leaves the task for the next split rather than ending icebath
func (d *Dispatcher) decompose(ctx context.Context, store *board.Store, id string) (outcome triage.Outcome, ok bool) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("board", store.Slug()).Str("task", id).Str("error", fmt.Sprint(p)).
				Msg("The dispatcher failed while it split a triage task")
			outcome, ok = triage.Outcome{}, false
		}
	}()
	return d.plans.Decompose(ctx, store, id, decomposer), true
}

// Tells the hooks, under the shared settings, what the pass over the board did
func (d *Dispatcher) dispatched(ctx context.Context, slug string, dry bool, result Result) {
	d.boards.Fire(ctx, "", "", hooks.BoardDispatched{Board: slug, Profile: d.boards.Settings("").Profile(), DryRun: dry,
		Outcome: result.Outcome(), Result: result.fields()})
}
