package board

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What a warning rule sees as limits, from the settings of the board's warnings
type Health struct {
	FailureThreshold, FailureLimit, CrashThreshold, CycleThreshold int
	Blocked, CycleWindow, Stranded, Lost                           time.Duration
	// Triage tasks are split on their own, and whether the helper models of that have a model to run on
	Decompose, Specifier, Decomposer bool
}

// One warning on a task
type Diagnosis struct {
	Task, Kind, Severity, Title, Detail string
	Actions                             []Action
	First, Last                         time.Time
	Count                               int
	Run                                 int64
	Data                                map[string]any
}

// What a person can do of a warning: a /kanban command, or an action of the screen
type Action struct {
	Kind, Label, Command string
	Suggested            bool
}

// Kinds of action
const (
	ActionCommand  = "command"
	ActionReclaim  = "reclaim"
	ActionReassign = "reassign"
	ActionComment  = "comment"
)

// Severities, most urgent last
const (
	Warning  = "warning"
	Error    = "error"
	Critical = "critical"
)

// Kinds of event the warnings read: the blocks of a task, the trips of its breaker, what put it in ready, what cleared a warning, and the
// changes of its workspace after an import parked it
var symptomKinds = []string{EventPhantomCards, EventPhantomRefs, EventCompleted, EventEdited, EventGaveUp, EventBlocked, EventUnblocked,
	EventCommented, EventClaimed, EventCreated, EventPromoted, EventPromotedManual, EventReclaimed, EventWoke, EventChanges,
	EventReviewReopened, EventStatus, EventInterrupted, EventStale, EventRateLimited, EventCrashed, EventSpawnFailed, EventTimedOut,
	EventViolation, EventReconciled, EventImported, EventAssigned, EventRehomed}

// Events after which a task waits in ready for a worker again: made, moved on, put back, woken, sent back, its run settled for another try,
// brought in from another board, or given to a profile
var readied = []string{EventCreated, EventPromoted, EventPromotedManual, EventReclaimed, EventUnblocked, EventWoke, EventChanges,
	EventReviewReopened, EventStatus, EventInterrupted, EventStale, EventRateLimited, EventCrashed, EventSpawnFailed, EventTimedOut,
	EventViolation, EventReconciled, EventImported, EventAssigned}

// A link of two tasks with the status of each
type taskLink struct {
	parent, child Task
}

// Warnings of the tasks of the board, or of one, most urgent first
func (s *Store) Diagnose(ctx context.Context, task string, health Health) ([]Diagnosis, error) {
	health = health.bounded()
	task = strings.TrimSpace(task)
	var tasks []Task
	var events []Event
	var runs []Run
	var edges []taskLink
	err := s.read(ctx, func(q sqlitex.Querier) error {
		listing, scope, args := `SELECT `+taskColumns+` FROM tasks WHERE status != ? ORDER BY created_at, id`,
			`task_id IN (SELECT id FROM tasks WHERE status != ?)`, []any{Archived}
		if task != "" {
			listing, scope, args = `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, `task_id = ?`, []any{task}
		}
		var err error
		if tasks, err = rowsOf(ctx, q, scanTask, listing, args...); err != nil || len(tasks) == 0 {
			return err
		}
		if events, err = symptomEvents(ctx, q, scope, args); err != nil {
			return err
		}
		if runs, err = rowsOf(ctx, q, scanRun, `SELECT `+runColumns+` FROM task_runs WHERE `+scope+` ORDER BY id`, args...); err != nil {
			return err
		}
		edges, err = linksOf(ctx, q, task)
		return err
	})
	if err != nil {
		return nil, err
	}
	if task != "" && len(tasks) == 0 {
		return nil, ErrNoTask
	}
	// Whether an attempt holds a task is asked of its lock, which only a running task has
	held := func(each Task) bool { return each.Status == Running && s.Alive(each.ID) }
	return s.judge(ctx, tasks, events, runs, edges, health, held), nil
}

// Events of the kinds the warnings read of the tasks the scope of task_id takes, oldest first
func symptomEvents(ctx context.Context, q sqlitex.Querier, scope string, args []any) ([]Event, error) {
	kinds := make([]any, len(symptomKinds))
	for i, kind := range symptomKinds {
		kinds[i] = kind
	}
	return rowsOf(ctx, q, scanEvent, `SELECT `+eventColumns+` FROM task_events e JOIN tasks t ON t.id = e.task_id WHERE e.`+scope+
		` AND e.kind IN (`+marks(len(kinds))+`) ORDER BY e.id`, append(slices.Clone(args), kinds...)...)
}

// Links of the board with the status of the task at each end, those of the task of the id alone when one is given
func linksOf(ctx context.Context, q sqlitex.Querier, task string) ([]taskLink, error) {
	links, linked := `SELECT l.parent_id, p.status, l.child_id, c.status FROM task_links l JOIN tasks p ON p.id = l.parent_id `+
		`JOIN tasks c ON c.id = l.child_id`, []any(nil)
	if task != "" {
		links, linked = links+` WHERE l.parent_id = ? OR l.child_id = ?`, []any{task, task}
	}
	return rowsOf(ctx, q, func(row scanner) (taskLink, error) {
		var link taskLink
		err := row.Scan(&link.parent.ID, &link.parent.Status, &link.child.ID, &link.child.Status)
		return link, err
	}, links, linked...)
}

// Warnings of the tasks from what was read of them, most urgent first, under limits bounded already; whether an attempt holds a task is
// asked of alive
func (s *Store) judge(ctx context.Context, tasks []Task, events []Event, runs []Run, edges []taskLink, health Health,
	alive func(Task) bool) []Diagnosis {
	eventsOf, runsOf := map[string][]Event{}, map[string][]Run{}
	for _, event := range events {
		eventsOf[event.Task] = append(eventsOf[event.Task], event)
	}
	for _, run := range runs {
		runsOf[run.Task] = append(runsOf[run.Task], run)
	}
	parents, children := map[string][]Task{}, map[string][]Task{}
	for _, link := range edges {
		parents[link.child.ID] = append(parents[link.child.ID], link.parent)
		children[link.parent.ID] = append(children[link.parent.ID], link.child)
	}
	shared := s.settings("")
	dispatching := shared.GetBool(kanbanconfig.Enabled)
	now := time.Now()
	var out []Diagnosis
	for _, each := range tasks {
		ill := symptoms{task: each, events: eventsOf[each.ID], runs: runsOf[each.ID], parents: parents[each.ID],
			children: children[each.ID], health: health, now: now, dispatching: dispatching}
		ill.alive = alive(each)
		// Why a ready task waits is asked of the board once it waited past the limit alone
		if ready, ok := ill.readySince(); ok && now.Sub(ready) >= health.Stranded {
			ill.cause, ill.remedies = s.cause(ctx, each, shared)
		}
		for _, rule := range []func() []Diagnosis{ill.phantomCards, ill.unplaced, ill.triageModel, ill.phantomRefs, ill.failures,
			ill.crashes, ill.reviewDeadlock, ill.openParents, ill.stuckBlocked, ill.cycling, ill.stranded, ill.lost} {
			out = append(out, rule()...)
		}
	}
	slices.SortStableFunc(out, func(a, b Diagnosis) int {
		if order := urgency(b.Severity) - urgency(a.Severity); order != 0 {
			return order
		}
		return b.Last.Compare(a.Last)
	})
	return out
}

// The limits as the rules use them: a failure warning at the failure limit when it names none, and every count at least one
func (h Health) bounded() Health {
	h.FailureLimit = max(h.FailureLimit, 1)
	if h.FailureThreshold <= 0 {
		h.FailureThreshold = h.FailureLimit
	}
	h.CrashThreshold, h.CycleThreshold = max(h.CrashThreshold, 1), max(h.CycleThreshold, 1)
	return h
}

// Rank of a severity, higher for more urgent
func urgency(severity string) int {
	return slices.Index([]string{Warning, Error, Critical}, severity)
}

// Why the ready task waits for a worker as far as the board can tell, with what a person can do of it: its assignee is no profile of this
// computer, the board may not start tasks as it, no icebath of this computer starts tasks, or the dispatcher's guard holds it back for
// now; empty when none of those does
func (s *Store) cause(ctx context.Context, task Task, shared *config.Config) (string, []Action) {
	dispatch := Action{Kind: ActionCommand, Label: "Look at Task board › Dispatch in /settings"}
	allowed := shared.GetStringSlice(kanbanconfig.Profiles)
	switch {
	case !s.boards.known(task.Assignee):
		return fmt.Sprintf("%s is no profile of this computer, so no icebath starts the task as it. The name may be misspelled, or the "+
			"profile deleted.", task.Assignee), nil
	case len(allowed) > 0 && !slices.Contains(allowed, task.Assignee):
		return fmt.Sprintf("the board may not start tasks as %s, which Allowed profiles under Task board › Dispatch in /settings leaves "+
			"out.", task.Assignee), []Action{dispatch}
	case !shared.GetBool(kanbanconfig.Enabled):
		return "Start tasks is off under Task board › Dispatch in /settings, so no icebath of this computer starts tasks.",
			[]Action{dispatch}
	}
	reason, err := s.Guard(ctx, task.ID, Ready, shared.GetDuration(kanbanconfig.Cooldown))
	if err != nil {
		return "", nil
	}
	switch reason {
	case "infrastructure_cooldown":
		words := "its last start failed in icebath itself, so it waits out the Rate limit pause under Task board › Dispatch in /settings " +
			"before it starts again."
		return words, []Action{{Kind: ActionCommand, Label: "Read the log: /kanban log " + task.ID, Command: "log " + task.ID}}
	case "rate_limit_cooldown":
		return "its provider limited the requests of its last run, so it waits out the Rate limit pause under Task board › Dispatch in " +
			"/settings before it starts again.", nil
	case "blocker_auth":
		words := fmt.Sprintf("its last failure says its provider refused a credential, a quota or an access, which starting it again "+
			"would only repeat. Once the sign-in of the profile is fixed in /providers, give the task to nobody and back to %s, which "+
			"clears that failure.", task.Assignee)
		nobody, back := "assign "+task.ID+" none", "assign "+task.ID+" "+task.Assignee
		return words, []Action{{Kind: ActionCommand, Label: "Fix the profile's sign-in: /providers", Suggested: true},
			{Kind: ActionCommand, Label: "Then give it to nobody: /kanban " + nobody, Command: nobody},
			{Kind: ActionCommand, Label: "And back: /kanban " + back, Command: back}}
	case "recent_success":
		return "it completed less than an hour ago and nothing has put it back to work since, so it waits for that hour to pass.", nil
	case "active_pr":
		return "a comment of the last day names a pull request and nothing has handed the task on since, so it waits a day from that " +
			"comment rather than start a second worker on the same change.", nil
	}
	return "", nil
}

// What the rules of the warnings read of one task: its events and runs oldest first, its parents and children with their statuses, the
// limits, the time of the look, whether an attempt holds it, whether an icebath of this computer starts tasks, and why it waits in ready
// with what a person can do of that, empty when the board can't tell
type symptoms struct {
	task              Task
	events            []Event
	runs              []Run
	parents, children []Task
	health            Health
	now               time.Time
	alive             bool
	dispatching       bool
	cause             string
	remedies          []Action
}

// Completion blocked for created cards that do not exist, cleared by a later completion or edit
func (f symptoms) phantomCards() []Diagnosis {
	hits := f.since(EventPhantomCards)
	if len(hits) == 0 {
		return nil
	}
	detail := "The completing worker declared created_cards that either didn't exist or weren't created by its profile. The completion " +
		"was blocked and the task stayed in its prior state. Usually means the worker hallucinated ids instead of capturing return " +
		"values from kanban_create."
	actions := append([]Action{{Kind: ActionComment, Label: "Add a comment explaining what to do"}}, f.recovery()...)
	return []Diagnosis{{
		Task:     f.task.ID,
		Kind:     "hallucinated_cards",
		Severity: Error,
		Title:    "Worker claimed cards that don't exist",
		Detail:   detail,
		Actions:  actions,
		First:    hits[0].At,
		Last:     hits[len(hits)-1].At,
		Count:    len(hits),
		Data:     map[string]any{"phantom_ids": payloadIDs(hits, "phantom_cards")},
	}}
}

// Task an import parked in triage, whose workspace was a folder of the computer it was exported from and points at none of this one yet,
// so the board's splits leave it alone and no worker could start in it
func (f symptoms) unplaced() []Diagnosis {
	if f.task.Status != Triage {
		return nil
	}
	var newest Event
	for i := len(f.events) - 1; i >= 0; i-- {
		if kind := f.events[i].Kind; kind == EventImported || kind == EventRehomed {
			newest = f.events[i]
			break
		}
	}
	if !parking(newest) {
		return nil
	}
	detail := fmt.Sprintf("This task came from a board exported on another computer, where it worked in a %s. That folder is not on this "+
		"computer, so the import parked the task in triage, and the board's splits leave it alone. Point it at a folder of this computer "+
		"with /kanban workspace %s dir:<path>, or at a git repository with /kanban workspace %s worktree:<path>, then move it on with "+
		"/kanban specify %s.", workspaceNoun(f.task.Workspace.Kind), f.task.ID, f.task.ID, f.task.ID)
	actions := []Action{{Kind: ActionCommand, Label: "Point its workspace: /kanban workspace " + f.task.ID + " dir:<path>", Suggested: true},
		{Kind: ActionCommand, Label: "Or at a repository: /kanban workspace " + f.task.ID + " worktree:<path>"}}
	return []Diagnosis{{
		Task:     f.task.ID,
		Kind:     "import_unplaced",
		Severity: Warning,
		Title:    "Imported task needs a workspace on this computer",
		Detail:   detail,
		Actions:  actions,
		First:    newest.At,
		Last:     newest.At,
		Count:    1,
		Data:     map[string]any{"workspace_kind": f.task.Workspace.Kind, "parked": true},
	}}
}

// What a person calls a workspace of the kind
func workspaceNoun(kind string) string {
	switch kind {
	case Worktree:
		return "git worktree"
	case Dir:
		return "folder"
	}
	return "scratch folder"
}

// Triage task whose helper model has no model to run on, so nothing writes it up or splits it
func (f symptoms) triageModel() []Diagnosis {
	if f.task.Status != Triage {
		return nil
	}
	primary, fallback, helper, other, role := f.health.Specifier, f.health.Decomposer, "Task specs", "Task splitting", "specifier"
	path := "Split triage is off, so triage tasks need /kanban specify, which uses the Task specs helper model."
	if f.health.Decompose {
		primary, fallback, helper, other, role = f.health.Decomposer, f.health.Specifier, "Task splitting", "Task specs", "decomposer"
		path = "Split triage is on, so the dispatcher needs the Task splitting helper model (with Task specs as a fallback for " +
			"tasks that are not split)."
	}
	if primary {
		return nil
	}
	actions := []Action{{Kind: ActionCommand, Label: "Pick a model for " + helper + " under Helper models in /settings", Suggested: true}}
	if !fallback {
		actions = append(actions, Action{Kind: ActionCommand, Label: "Or pick a model for " + other + " under Helper models in /settings"})
	}
	actions = append(actions, Action{Kind: ActionCommand, Label: "Or add a provider to the planner profile in /providers"})
	if !f.health.Decompose {
		actions = append(actions, f.command("Specify manually", "specify "+f.task.ID, false))
	}
	detail := "This task is still in triage and no helper model can take it. " + path + " A helper model left on its default runs on a " +
		"provider of the planner profile, and that profile has none. Pick a model for the helper under Helper models in /settings, or add " +
		"a provider to the planner profile in /providers so the helper can run on it."
	return []Diagnosis{{
		Task:     f.task.ID,
		Kind:     "triage_aux_unavailable",
		Severity: Warning,
		Title:    "Triage " + role + " has no usable model",
		Detail:   detail,
		Actions:  actions,
		First:    f.now,
		Last:     f.now,
		Count:    1,
		Data:     map[string]any{"task_id": f.task.ID, "auto_decompose": f.health.Decompose, "primary_helper": helper},
	}}
}

// Advisory for completion summaries naming task ids that do not resolve
func (f symptoms) phantomRefs() []Diagnosis {
	hits := f.since(EventPhantomRefs)
	if len(hits) == 0 {
		return nil
	}
	detail := "The completion summary mentions task ids that don't resolve in this board's database. The completion itself succeeded, " +
		"but downstream consumers parsing the summary may be pointed at cards that never existed."
	return []Diagnosis{{
		Task:     f.task.ID,
		Kind:     "prose_phantom_refs",
		Severity: Warning,
		Title:    "Completion summary references unknown task ids",
		Detail:   detail,
		Actions:  f.recovery(),
		First:    hits[0].At,
		Last:     hits[len(hits)-1].At,
		Count:    len(hits),
		Data:     map[string]any{"phantom_refs": payloadIDs(hits, "phantom_refs")},
	}}
}

// Words a failure of the runs of a task is named by in a warning's title
var failureLabels = map[string]string{OutcomeSpawnFailed: "spawn", OutcomeTimedOut: "timeout", OutcomeCrashed: "crash"}

// Consecutive failures at or past the threshold, or a block after one attempt the provider refused for good
func (f symptoms) failures() []Diagnosis {
	switch f.task.Status {
	case Done, Archived, Running:
		return nil
	}
	threshold, limit, failures := f.health.FailureThreshold, f.health.FailureLimit, f.task.Failures
	terminal := f.refused()
	if !terminal && failures < threshold {
		return nil
	}
	var recent string
	var run int64
	for i := len(f.runs) - 1; i >= 0; i-- {
		if outcome := f.runs[i].Outcome; failureLabels[outcome] != "" {
			recent, run = outcome, f.runs[i].ID
			break
		}
	}
	var actions []Action
	switch {
	case recent == OutcomeSpawnFailed && f.task.Assignee != "":
		actions = append(actions, Action{Kind: ActionCommand, Label: "Check the profile on the Profiles screen: /profiles", Suggested: true},
			Action{Kind: ActionCommand, Label: "Fix the profile's sign-in: /providers"})
	case recent == OutcomeTimedOut || recent == OutcomeCrashed:
		actions = append(actions, f.log())
	}
	actions = append(actions, f.recovery()...)
	severity := Error
	if failures >= threshold*2 {
		severity = Critical
	}
	snippet := errorSnippet(f.task.LastFailure)
	label := cmp.Or(failureLabels[recent], "failure")
	var title, detail string
	switch {
	case terminal:
		title = "Provider rejected this profile's credential or model — blocked after one attempt"
		detail = fmt.Sprintf("The worker's provider call failed with an error a retry cannot fix (revoked or invalid API key, model not "+
			"found), so the dispatcher blocked the task instead of spending the %d-attempt retry budget on it. Full last error:\n\n%s\n\n"+
			"Fix the assignee profile's provider credentials/model, then unblock the task.", limit, snippet)
	case snippet != "":
		title = fmt.Sprintf("Agent %s x%d: %s", label, failures, headline(snippet, 160))
		detail = fmt.Sprintf("This task has failed %d times in a row (most recent: %s). Full last error:\n\n%s\n\nThe dispatcher circuit "+
			"breaker is configured for %d consecutive non-success attempts. Fix the root cause and reclaim or unblock the task to retry.",
			failures, label, snippet, limit)
	default:
		title = fmt.Sprintf("Agent %s x%d (no error recorded)", label, failures)
		detail = fmt.Sprintf("This task has failed %d times in a row (most recent: %s) but no error text was captured. Check the "+
			"suggested command or the worker log.", failures, label)
	}
	data := map[string]any{"consecutive_failures": failures, "most_recent_outcome": strs.Nullable(recent),
		"last_error": strs.Nullable(f.task.LastFailure), "failure_threshold": threshold, "failure_limit": limit}
	return []Diagnosis{{
		Task:     f.task.ID,
		Kind:     "repeated_failures",
		Severity: severity,
		Title:    title,
		Detail:   detail,
		Actions:  actions,
		First:    f.now,
		Last:     f.now,
		Count:    failures,
		Run:      run,
		Data:     data,
	}}
}

// Trailing crashed runs at or past the crash threshold, left to the failures warning once that one fires
func (f symptoms) crashes() []Diagnosis {
	switch f.task.Status {
	case Done, Archived, Running:
		return nil
	}
	if f.task.Failures >= f.health.FailureThreshold {
		return nil
	}
	crashes, failure := 0, ""
	var run int64
scan:
	for i := len(f.runs) - 1; i >= 0; i-- {
		switch f.runs[i].Outcome {
		case OutcomeCrashed:
			if crashes++; crashes == 1 {
				failure, run = f.runs[i].Error, f.runs[i].ID
			}
		case OutcomeCompleted, OutcomeReclaimed:
			break scan
		}
	}
	threshold := f.health.CrashThreshold
	if crashes < threshold {
		return nil
	}
	severity := Error
	if crashes >= threshold*2 {
		severity = Critical
	}
	snippet := errorSnippet(failure)
	title := fmt.Sprintf("Agent crashed %dx (no error recorded)", crashes)
	detail := fmt.Sprintf("The last %d runs ended with outcome=crashed but no error text was captured. Check the worker log for more.",
		crashes)
	if snippet != "" {
		title = fmt.Sprintf("Agent crashed %dx: %s", crashes, headline(snippet, 160))
		detail = fmt.Sprintf("The last %d runs ended with outcome=crashed. Full last error:\n\n%s", crashes, snippet)
	}
	return []Diagnosis{{
		Task:     f.task.ID,
		Kind:     "repeated_crashes",
		Severity: severity,
		Title:    title,
		Detail:   detail,
		Actions:  append([]Action{f.log()}, f.recovery()...),
		First:    f.now,
		Last:     f.now,
		Count:    crashes,
		Run:      run,
		Data:     map[string]any{"consecutive_crashes": crashes, "last_error": strs.Nullable(failure)},
	}}
}

// Block for review whose children wait on the blocked implementation to be done
func (f symptoms) reviewDeadlock() []Diagnosis {
	if f.task.Status != Blocked {
		return nil
	}
	block, found := Event{}, false
	for i := len(f.events) - 1; i >= 0 && !found; i-- {
		block, found = f.events[i], f.events[i].Kind == EventBlocked
	}
	if !found {
		return nil
	}
	reason := strings.TrimSpace(payloadText(block, "reason"))
	if !strings.HasPrefix(strings.ToLower(reason), "review-required:") {
		return nil
	}
	var waiting []string
	for _, child := range f.children {
		if child.Status == Todo {
			waiting = append(waiting, child.ID)
		}
	}
	if len(waiting) == 0 {
		return nil
	}
	detail := "This implementation is sticky-blocked for review while its downstream task(s) require the implementation to be done or " +
		"archived before they can run. Complete the finished phase, unlink the incorrect dependency, or migrate this workflow to the " +
		"first-class review lifecycle."
	actions := []Action{f.command("Complete the finished implementation phase", "complete "+f.task.ID, true),
		f.command("Or unlink the incorrectly gated reviewer", "unlink "+f.task.ID+" "+waiting[0], false)}
	return []Diagnosis{{
		Task:     f.task.ID,
		Kind:     "review_dependency_deadlock",
		Severity: Error,
		Title:    fmt.Sprintf("Review handoff blocks %d dependent task(s)", len(waiting)),
		Detail:   detail,
		Actions:  actions,
		First:    block.At,
		Last:     block.At,
		Count:    len(waiting),
		Data:     map[string]any{"blocked_parent_id": f.task.ID, "waiting_child_ids": waiting, "block_reason": reason},
	}}
}

// Running task with a parent that is neither done nor archived
func (f symptoms) openParents() []Diagnosis {
	if f.task.Status != Running {
		return nil
	}
	var open []map[string]any
	var ids []string
	for _, parent := range f.parents {
		if !doneOrArchived(parent.Status) {
			open = append(open, map[string]any{"id": parent.ID, "status": parent.Status})
			ids = append(ids, parent.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	detail := "This card is running concurrently with a parent it declares a dependency on, so the parent's work is not serialised ahead " +
		"of it and completion will be refused until every parent is done or archived. Finish the parent, or unlink the edge if it was " +
		"never meant to gate this run."
	return []Diagnosis{{
		Task:     f.task.ID,
		Kind:     "running_with_open_parents",
		Severity: Warning,
		Title:    fmt.Sprintf("Running while %d parent(s) are not done", len(ids)),
		Detail:   detail,
		Actions:  []Action{f.command("Unlink the parent that should not gate this run", "unlink "+ids[0]+" "+f.task.ID, false)},
		First:    cmp.Or(f.task.Started, f.now),
		Last:     f.now,
		Count:    len(ids),
		Data:     map[string]any{"open_parents": open},
	}}
}

// Blocked past the blocked limit with no comment or unblock since the last block
func (f symptoms) stuckBlocked() []Diagnosis {
	if f.task.Status != Blocked {
		return nil
	}
	blocked := f.latest(EventBlocked)
	if blocked.IsZero() {
		return nil
	}
	age := f.now.Sub(blocked)
	if age < f.health.Blocked {
		return nil
	}
	for _, event := range f.events {
		if (event.Kind == EventCommented || event.Kind == EventUnblocked) && event.At.After(blocked) {
			return nil
		}
	}
	hours := int64(age / time.Hour)
	detail := fmt.Sprintf("This task transitioned to blocked %dh ago and has had no comments or unblock attempts since. Blocked tasks are "+
		"waiting for human input — check the block reason and either unblock with feedback or answer with a comment.", hours)
	return []Diagnosis{{
		Task:     f.task.ID,
		Kind:     "stuck_in_blocked",
		Severity: Warning,
		Title:    fmt.Sprintf("Task has been blocked for %dh", hours),
		Detail:   detail,
		Actions:  []Action{{Kind: ActionComment, Label: "Add a comment / unblock the task", Suggested: true}},
		First:    blocked,
		Last:     blocked,
		Count:    1,
		Data:     map[string]any{"blocked_at": blocked.Unix(), "age_hours": math.Round(age.Hours()*10) / 10},
	}}
}

// Blocks after an unblock at or past the cycle limit within the cycle window
func (f symptoms) cycling() []Diagnosis {
	window := f.health.CycleWindow
	cutoff := f.now.Add(-window)
	cycles := 0
	var first, last time.Time
	unblocked := false
	for _, event := range f.events {
		if event.At.Before(cutoff) {
			continue
		}
		switch event.Kind {
		case EventBlocked:
			if first.IsZero() {
				first = event.At
			}
			if unblocked {
				cycles, last, unblocked = cycles+1, event.At, false
			}
		case EventUnblocked:
			unblocked = true
		}
	}
	if cycles < f.health.CycleThreshold {
		return nil
	}
	detail := fmt.Sprintf("This task has been blocked %d times after being unblocked, suggesting the unblock is not addressing the root "+
		"cause and the worker keeps hitting the same wall. Review the block reasons in the event history; a different intervention "+
		"(reassign, change scope, archive) may be needed.", cycles)
	return []Diagnosis{{
		Task:     f.task.ID,
		Kind:     "block_unblock_cycling",
		Severity: Warning,
		Title:    fmt.Sprintf("Task block→unblock cycled %dx in %dh", cycles, int64(window/time.Hour)),
		Detail:   detail,
		Actions:  []Action{f.command("Check block reasons", "events "+f.task.ID, true)},
		First:    cmp.Or(first, f.now),
		Last:     cmp.Or(last, f.now),
		Count:    cycles,
		Data:     map[string]any{"cycles": cycles, "window_seconds": int64(window / time.Second)},
	}}
}

// Assigned ready task no worker took for longer than the waiting limit, with why it waits as far as the board can tell
func (f symptoms) stranded() []Diagnosis {
	ready, ok := f.readySince()
	if !ok {
		return nil
	}
	age, limit := f.now.Sub(ready), f.health.Stranded
	if age < limit {
		return nil
	}
	shown := ageText(age)
	cause := f.cause
	if cause == "" {
		cause = fmt.Sprintf("no icebath of this computer that runs the schedules of %s has taken it. Such an icebath may not be running, "+
			"or Tasks at once and Tasks per profile under Task board › Dispatch in /settings may hold it back.", f.task.Assignee)
	}
	actions := append([]Action{{Kind: ActionReassign, Label: "Reassign to a different worker"}}, f.remedies...)
	actions = append(actions, f.command("Check dispatcher status", "diagnostics", false))
	data := map[string]any{"ready_since": ready.Unix(), "age_seconds": int64(age / time.Second), "assignee": f.task.Assignee,
		"threshold_seconds": int64(limit / time.Second)}
	return []Diagnosis{{
		Task:     f.task.ID,
		Kind:     "stranded_in_ready",
		Severity: ageSeverity(age, limit),
		Title:    fmt.Sprintf("Ready for %s with no worker", shown),
		Detail:   fmt.Sprintf("This task has been ready for %s but nothing has claimed it: %s", shown, cause),
		Actions:  actions,
		First:    ready,
		Last:     ready,
		Count:    1,
		Data:     data,
	}}
}

// When the assigned ready task no attempt holds began to wait for a worker; false for any other task
func (f symptoms) readySince() (time.Time, bool) {
	if f.task.Status != Ready || f.task.Claim != "" || strings.TrimSpace(f.task.Assignee) == "" {
		return time.Time{}, false
	}
	ready := cmp.Or(f.latest(readied...), f.task.Created)
	return ready, !ready.IsZero()
}

// Running task no attempt holds, whose worker gave no sign of progress for longer than the lost limit
func (f symptoms) lost() []Diagnosis {
	if f.task.Status != Running || f.alive {
		return nil
	}
	seen := f.task.Heartbeat
	for _, run := range f.runs {
		if run.ID == f.task.Run {
			seen = latestOf(seen, run.Heartbeat, run.Started)
		}
	}
	seen = cmp.Or(latestOf(seen, f.task.Started), f.task.Created)
	age, limit := f.now.Sub(seen), f.health.Lost
	if age < limit {
		return nil
	}
	shown := ageText(age)
	detail := fmt.Sprintf("Nothing is executing this card and nothing has put it back: no icebath holds its attempt, and its worker gave "+
		"no sign of progress for %s. ", shown)
	if f.dispatching {
		detail += "An icebath that passes over the board puts such a task back in ready, and none has done so yet. Check the card's log, " +
			"then reclaim it."
	} else {
		detail += "Start tasks is off under Task board › Dispatch in /settings, so no icebath passes over the board to put it back. Check " +
			"the card's log, then reclaim it."
	}
	actions := []Action{{Kind: ActionReclaim, Label: "Reclaim the dead claim", Suggested: true},
		f.command("Reclaim with a command", "reclaim "+f.task.ID, false), f.log()}
	data := map[string]any{"last_seen": seen.Unix(), "age_seconds": int64(age / time.Second), "claim": strs.Nullable(f.task.Claim),
		"lost_seconds": int64(limit / time.Second)}
	return []Diagnosis{{
		Task:     f.task.ID,
		Kind:     "stale_running",
		Severity: ageSeverity(age, limit),
		Title:    fmt.Sprintf("Running %s with no live worker", shown),
		Detail:   detail,
		Actions:  actions,
		First:    seen,
		Last:     seen,
		Count:    1,
		Run:      f.task.Run,
		Data:     data,
	}}
}

// Events of the kind with no completion or edit of the task after them, oldest first
func (f symptoms) since(kind string) []Event {
	var active []Event
	for _, event := range f.events {
		switch event.Kind {
		case EventCompleted, EventEdited:
			active = active[:0]
		case kind:
			active = append(active, event)
		}
	}
	return active
}

// Time of the newest event of the kinds, zero for none
func (f symptoms) latest(kinds ...string) time.Time {
	var newest time.Time
	for _, event := range f.events {
		if slices.Contains(kinds, event.Kind) {
			newest = latestOf(newest, event.At)
		}
	}
	return newest
}

// Whether the newest trip of the breaker since the task last moved on blocked it on a provider error a retry can't fix
func (f symptoms) refused() bool {
	for i := len(f.events) - 1; i >= 0; i-- {
		switch event := f.events[i]; event.Kind {
		case EventUnblocked, EventPromoted, EventPromotedManual, EventCompleted, EventClaimed:
			return false
		case EventGaveUp:
			return payloadFlag(event, "terminal_provider")
		}
	}
	return false
}

// Actions every warning falls back on: reclaiming a running task, and giving the task to another profile
func (f symptoms) recovery() []Action {
	var actions []Action
	if f.task.Status == Running {
		actions = append(actions, Action{Kind: ActionReclaim, Label: "Reclaim task"})
	}
	return append(actions, Action{Kind: ActionReassign, Label: "Reassign to different profile"})
}

// Action that runs the words of /kanban, its label naming them
func (f symptoms) command(label, words string, suggested bool) Action {
	return Action{Kind: ActionCommand, Label: label + ": /kanban " + words, Command: words, Suggested: suggested}
}

// Suggested action that reads the log of the task's worker
func (f symptoms) log() Action {
	return f.command("Read the log", "log "+f.task.ID, true)
}

// The newest of the times
func latestOf(times ...time.Time) time.Time {
	var newest time.Time
	for _, at := range times {
		if at.After(newest) {
			newest = at
		}
	}
	return newest
}

// First 500 characters of an error trimmed, with an ellipsis when it was longer; empty for none
func errorSnippet(text string) string {
	text = strings.TrimSpace(text)
	if head := strs.Head(text, 500); len(head) < len(text) {
		return head + "…"
	}
	return text
}

// A length of time as a warning shows it: hours with one decimal from an hour on, else whole minutes
func ageText(age time.Duration) string {
	if age >= time.Hour {
		return fmt.Sprintf("%.1fh", age.Hours())
	}
	return fmt.Sprintf("%dm", int64(age/time.Minute))
}

// Severity of a wait past its limit: a warning, an error from twice the limit and critical from six times; a warning for no limit
func ageSeverity(age, limit time.Duration) string {
	switch {
	case limit <= 0:
		return Warning
	case age >= limit*6:
		return Critical
	case age >= limit*2:
		return Error
	}
	return Warning
}

// Text the payload of the event holds under the key, empty for none
func payloadText(event Event, key string) string {
	text, _ := event.Payload[key].(string)
	return text
}

// Whether the payload of the event holds a true value under the key: true, a number other than zero, or text that is not empty
func payloadFlag(event Event, key string) bool {
	switch value := event.Payload[key].(type) {
	case bool:
		return value
	case float64:
		return value != 0
	case string:
		return value != ""
	}
	return false
}

// Ids the payloads of the events list under the key, each once in the order first seen; never nil
func payloadIDs(events []Event, key string) []string {
	ids := []string{}
	for _, event := range events {
		items, _ := event.Payload[key].([]any)
		for _, item := range items {
			if id := strings.TrimSpace(fmt.Sprint(item)); id != "" && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}
