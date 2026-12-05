package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The dispatcher: every pass it looks at each board, settles attempts that died, wakes, promotes and splits tasks, and starts ready and
// review tasks of the profiles whose schedules this icebath runs as sessions of those profiles
type Dispatcher struct {
	config *config.Config
	boards *board.Boards
	host   *runner.Runner
	plans  *triage.Triage
	skills *skills.Registry

	mu sync.Mutex
	// Attempts going on in this icebath, by board and task
	attempts map[string]*attempt
	// Boards whose file can't be opened, passed over until the file changes or a while passed, by slug
	broken map[string]fileState
	// Passes in a row each board had ready work that passes its checks and none started, what the last of them held back, and when that
	// was last warned of
	stuck    map[string]int
	withheld map[string]string
	warned   map[string]time.Time
	// When the follows of each board were last tidied
	tidied map[string]time.Time
	// How the attempts of each board settled since its last pass
	settled map[string]*tally
	// Counted crashes of the attempts of each board in the last interval, for a failure many attempts share
	crashes map[string][]crash
	// off records whether the last pass found task starts turned off in the settings, and derived is the memory-based cap on running tasks
	// when no setting sets a cap. Each is logged when it changes
	off     bool
	derived int
	// How hard low memory held back the starts of each board at its last pass, logged as it changes
	pressure map[string]string
}

func New(cfg *config.Config, boards *board.Boards, host *runner.Runner, plans *triage.Triage, skillset *skills.Registry) *Dispatcher {
	return &Dispatcher{config: cfg, boards: boards, host: host, plans: plans, skills: skillset, attempts: map[string]*attempt{},
		broken: map[string]fileState{}, stuck: map[string]int{}, withheld: map[string]string{}, warned: map[string]time.Time{},
		tidied: map[string]time.Time{}, settled: map[string]*tally{}, crashes: map[string][]crash{}}
}

// The source of the runs of board tasks
func (d *Dispatcher) Sources() []runner.Source {
	return []runner.Source{{Name: board.Source, Title: "Task board"}}
}

// How long after the server starts the first pass goes
const firstPass = 5 * time.Second

// The dispatcher as a service of this icebath
func (d *Dispatcher) Service() runner.Service {
	return runner.Service{Name: "kanban", Title: "Kanban", About: "Starts ready board tasks and settles their attempts",
		Claims: true}
}

// Start passes over the boards every interval while one exists. It waits in Await, with no timer, while none exists.
// The first pass after a board appears waits firstPass.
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

// One pass over every board that is not archived while the settings let the board start tasks, a board whose file can't be opened passed
// over. The settings turning that off or on again are logged
func (d *Dispatcher) tick(ctx context.Context) error {
	on := d.config.GetBool(kanbanconfig.Enabled)
	d.mu.Lock()
	changed := on == d.off
	d.off = !on
	d.mu.Unlock()
	switch {
	case changed && !on:
		log.Info().Msg("Start tasks is off in the settings, so this icebath does not start board tasks")
	case changed:
		log.Info().Msg("Start tasks is on again in the settings, so the boards start their tasks in this icebath")
	}
	if !on {
		return nil
	}
	boards, err := d.boards.List(false)
	if err != nil {
		log.Warn().Err(err).Msg("The boards could not be listed for a dispatcher pass")
		return nil
	}
	for _, listed := range boards {
		if ctx.Err() != nil {
			return nil
		}
		// Opening the default board creates it, and a pass must not create a board.
		if !d.boards.Made(listed.Slug) {
			continue
		}
		store := d.open(listed.Slug)
		if store == nil {
			continue
		}
		if _, err := d.over(ctx, store, false, 0); err != nil && ctx.Err() == nil {
			log.Warn().Str("board", listed.Slug).Err(err).Msg("A dispatcher pass over a board failed")
		}
	}
	return nil
}

// How long a board whose file can't be opened is passed over while its file stays as it was
const brokenWait = 5 * time.Minute

// The file of a board as a pass found it: its path, its version and whether it was settled (fsx.Settled), and when that was seen
type fileState struct {
	path    string
	version string
	settled bool
	seen    time.Time
}

// Whether the file is as it was
func (f fileState) same(other fileState) bool {
	return f.path == other.path && f.version == other.version
}

// Store of the board for a pass, nil for one archived meanwhile or whose file can't be opened, which is told once and passed over until
// its path or its version changes or a while passed. One changed a moment ago is tried on each pass, as a change right after it may keep
// its version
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
			log.Info().Str("board", slug).Msg("A board whose file could not be opened opens again")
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

// Longest a stop of a profile waits for its attempts to settle
const stopWait = 30 * time.Second

// Ends the attempts of the profile here without a next turn, its folder about to move or go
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
			log.Warn().Str("profile", profile).Msg("Task board workers did not stop in time when their profile's folder was moved or removed")
			return errors.New(unstoppedWords)
		}
	}
	return nil
}

// Why the profile's folder can't move or go now: attempts of it going on here. Empty when none
func (d *Dispatcher) Holds(profile string) string {
	held := d.held(profile)
	if len(held) == 0 {
		return ""
	}
	return holdsText(held)
}

// Whether an attempt of the task runs in this icebath
func (d *Dispatcher) Running(slug, task string) bool {
	slug = cmp.Or(slug, d.boards.Current())
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.attempts[key(slug, task)]
	return ok
}

// Why a ready task of the profile would wait rather than start, empty when an icebath will start it. The default profile a task of no
// profile goes to is named as the settings write it, never as the value of a variable it names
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
	if !d.host.Served(profile) {
		return fmt.Sprintf(unservedWait, named)
	}
	return ""
}

// Why ready tasks of the profiles would wait rather than start, each reason once in the order of the profiles, as Presence tells each: a
// profile is asked of once however many of them come to it, as the empty one comes to the default assignee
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

// Passes in a row with ready work and nothing started after which a board is warned of, and how often the warning is logged
const (
	stuckPasses = 6
	stuckWarn   = 5 * time.Minute
)

// What the board's passes said last of ready work none of them started, empty while the board is not stuck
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

// Counts a pass over the board that had ready work passing its checks and started none, with what it held back, warning at most every
// few minutes once it went on for several passes. A pass that started a task or had none to start counts again from nothing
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

// What a pass held back of the lanes of its board, as the line of a board whose ready work waits on and on tells it: the tasks each guard
// held, those of profiles that run as many as they may, the runs the provider limited and the pressure of the memory. Empty for none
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

// Why the profile may run no task of the board on this computer: it is not here, or not among the profiles the board may start tasks as;
// empty when it may. Named is the profile as a user is told it
func (d *Dispatcher) unusable(profile, named string) string {
	if !d.config.Exists(profile) {
		return fmt.Sprintf(missingWait, named)
	}
	if allowed := d.config.GetStringSlice(kanbanconfig.Profiles); len(allowed) > 0 && !slices.Contains(allowed, profile) {
		return fmt.Sprintf(barredWait, named)
	}
	return ""
}

// Profile that takes ready tasks nobody was given, empty when none is set or the one set may run no task here
func (d *Dispatcher) fallback() string {
	name := strings.TrimSpace(d.config.GetString(kanbanconfig.DefaultAssignee))
	if name == "" || d.unusable(name, name) != "" {
		return ""
	}
	return name
}

// Board and task an attempt is known by among those this icebath runs
func key(slug, task string) string { return slug + "/" + task }

// Attempts this icebath runs as the profile, in the order of their boards and tasks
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

// Lets the attempt go once it ended: out of those this icebath runs, its context ended and its end told
func (d *Dispatcher) forget(a *attempt) {
	d.mu.Lock()
	if d.attempts[a.key] == a {
		delete(d.attempts, a.key)
	}
	d.mu.Unlock()
	a.cancel()
	close(a.done)
}

// Settles the run of the task nothing else closed as the ending says, counted for the board's next pass and written in the task's log;
// false when the board refused it, the run having closed meanwhile, or it could not be written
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
				Msg("An attempt was not settled because its run closed in the meantime")
		} else {
			log.Warn().Str("board", store.Slug()).Str("task", task.ID).Int64("run", run.ID).Err(err).
				Msg("An attempt at a task could not be settled")
		}
		return board.Settled{}, false
	}
	d.count(store.Slug(), task.ID, ending.Outcome, settled)
	outcome := ending.Outcome
	if settled.GaveUp {
		outcome = board.OutcomeGaveUp
	}
	logged(store, task.ID, fmt.Sprintf("Settled as %s, the task back in %s: %s", outcome, settled.Status, ending.Error))
	log.Info().Str("board", store.Slug()).Str("task", task.ID).Int64("run", run.ID).Str("outcome", outcome).Str("status", settled.Status).
		Int("failures", settled.Failures).Msg("Settled an attempt at a board task")
	return settled, true
}

// The ending of a crash with the end of the worker's last reply after its words and kept in its event as the worker's output. Any other
// ending as it is, since the words of a worker kept as the last failure of a task its guard reads would hold its next start back when
// they name a login or a limit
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

// Text of the last reply the worker wrote in its session, as the store of its profile keeps it. Empty for none, or a session that can't be
// read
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

// Tells the hooks of the task's assignee that its worker went away or stopped making progress, and where the task went
func (d *Dispatcher) staled(ctx context.Context, store *board.Store, task board.Task, run board.Run, session string, stale bool,
	settled board.Settled) {
	d.boards.Fire(ctx, task.Assignee, task.ID, hooks.BoardWorkerStale{Board: hooks.Board{Board: store.Slug(), Task: task.ID,
		Profile: d.boards.Settings(task.Assignee).Profile()}, Assignee: task.Assignee, Run: run.ID, Session: session, Stale: stale,
		Retry: settled.Status})
}

// How the attempts of a board settled since its last pass
type tally struct {
	reclaimed, interrupted, crashed, timedOut, stale, gaveUp, rateLimited int
	// Tasks of each count, by the outcome it counts, gave_up for one that tripped, in the order they settled
	ended map[string][]string
}

// Counts a settle of the task for the board's next pass by how it ended, the task kept with those that ended the same way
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

// Adds how the attempts of the board settled since its last pass, and their tasks, to what this pass did. A pass takes them, so the next
// counts again from nothing. A dry run reads them and leaves them for the pass after it to tell as well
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

// A counted crash of an attempt: the start of its words, and when
type crash struct {
	print string
	at    time.Time
}

// systemicCrashes is how many crashes with one cause in one interval make a failure that every attempt shares, rather than a single task's
// failure. printLength is how many leading characters of a crash's words make the key that matches its cause. The key is internal and is
// never shown.
const (
	systemicCrashes = 3
	printLength     = 80
)

// Runs of digits, which numbers and times in the words of a crash are made alike by
var digits = regexp.MustCompile(`\d+`)

// Start of the words of a crash, in lower case with its numbers and times made alike, which crashes of one cause share
func fingerprint(words string) string {
	return strings.TrimSpace(digits.ReplaceAllString(strings.ToLower(strs.Head(words, printLength)), "#"))
}

// Records counted crashes of the board's attempts and tells of each whether as many crashes of its cause came within the last interval as
// make a failure every attempt shares, which trips each of them for good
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
