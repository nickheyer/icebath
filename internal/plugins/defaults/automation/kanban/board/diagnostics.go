package board

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Health configures warning thresholds and helper model availability for board diagnostics.
type Health struct {
	FailureThreshold, FailureLimit, CrashThreshold, CycleThreshold int
	Blocked, CycleWindow, Stranded, Lost                           time.Duration
	// Whether triage tasks auto-decompose and whether specifier/decomposer models are configured.
	Decompose, Specifier, Decomposer bool
}

// Diagnosis represents a diagnostic warning on a task.
type Diagnosis struct {
	Task, Kind, Severity, Title, Detail string
	Actions                             []Action
	First, Last                         time.Time
	Count                               int
	Run                                 int64
	Data                                map[string]any
}

// Action represents a suggested remedy: /kanban words to run, another slash command, or a typed action named by its kind.
type Action struct {
	Kind, Label, Command string
	Suggested            bool
	// Slash command outside /kanban the remedy runs (such as /providers), or empty.
	Slash string
	// Workspace kind a workspace action sets (dir or worktree) once a path is picked.
	Workspace string
}

// Supported remediation action kinds.
const (
	ActionCommand   = "command"
	ActionReclaim   = "reclaim"
	ActionReassign  = "reassign"
	ActionComment   = "comment"
	ActionWorkspace = "workspace"
)

// Slash commands that remedies outside the board point at.
const (
	slashProviders = "/providers"
	slashProfiles  = "/profiles"
)

// settingsOf returns the slash command opening the settings section key.
func settingsOf(key string) string {
	return "/settings " + key
}

// helperSection returns the settings section key of a helper model task.
func helperSection(task string) string {
	return auxiliaryconfig.Key + "." + task
}

// Diagnostic severities ordered from lowest to highest urgency.
const (
	Warning  = "warning"
	Error    = "error"
	Critical = "critical"
)

// Event kinds queried when evaluating task health rules.
var symptomKinds = []string{EventPhantomCards, EventPhantomRefs, EventCompleted, EventEdited, EventGaveUp, EventBlocked, EventUnblocked,
	EventCommented, EventClaimed, EventCreated, EventPromoted, EventPromotedManual, EventReclaimed, EventWoke, EventChanges,
	EventReviewReopened, EventStatus, EventInterrupted, EventStale, EventRateLimited, EventCrashed, EventSpawnFailed, EventTimedOut,
	EventViolation, EventReconciled, EventImported, EventAssigned, EventRehomed}

// Event kinds that return or place a task into ready.
var readied = []string{EventCreated, EventPromoted, EventPromotedManual, EventReclaimed, EventUnblocked, EventWoke, EventChanges,
	EventReviewReopened, EventStatus, EventInterrupted, EventStale, EventRateLimited, EventCrashed, EventSpawnFailed, EventTimedOut,
	EventViolation, EventReconciled, EventImported, EventAssigned}

// taskLink pairs a dependency edge with both endpoint task statuses.
type taskLink struct {
	parent, child Task
}

// Diagnose evaluates health rules for all active tasks (or one task by ID), sorted by urgency.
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
	// Only running tasks hold an attempt lock file.
	held := func(each Task) bool { return each.Status == Running && s.Alive(each.ID) }
	return s.judge(ctx, tasks, events, runs, edges, health, held), nil
}

// symptomEvents loads diagnostic-relevant events matching scope in chronological order.
func symptomEvents(ctx context.Context, q sqlitex.Querier, scope string, args []any) ([]Event, error) {
	kinds := make([]any, len(symptomKinds))
	for i, kind := range symptomKinds {
		kinds[i] = kind
	}
	return rowsOf(ctx, q, scanEvent, `SELECT `+eventColumns+` FROM task_events e JOIN tasks t ON t.id = e.task_id WHERE e.`+scope+
		` AND e.kind IN (`+marks(len(kinds))+`) ORDER BY e.id`, append(slices.Clone(args), kinds...)...)
}

// linksOf loads dependency edges with endpoint statuses, optionally filtered to one task.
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

// judge evaluates all health rules across tasks and sorts findings by severity and recency.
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
		// Diagnose dispatch blockers only once a task exceeds the stranded threshold.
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

// bounded clamps all count thresholds to at least 1.
func (h Health) bounded() Health {
	h.FailureLimit, h.FailureThreshold = max(h.FailureLimit, 1), max(h.FailureThreshold, 1)
	h.CrashThreshold, h.CycleThreshold = max(h.CrashThreshold, 1), max(h.CycleThreshold, 1)
	return h
}

// urgency returns the sort rank for a severity level.
func urgency(severity string) int {
	return slices.Index([]string{Warning, Error, Critical}, severity)
}

// cause explains why an assigned ready task has not been dispatched and returns suggested actions.
func (s *Store) cause(ctx context.Context, task Task, shared *config.Config) (string, []Action) {
	dispatch := Action{Kind: ActionCommand, Label: "Inspect Task board › Dispatch in /settings", Slash: settingsOf(kanbanconfig.DispatchKey)}
	allowed := shared.GetStringSlice(kanbanconfig.Profiles)
	switch {
	case !s.boards.known(task.Assignee):
		return fmt.Sprintf("%s is not a configured profile on this machine, so no worker can start this task. Check for typos or "+
			"deleted profiles.", task.Assignee), nil
	case len(allowed) > 0 && !slices.Contains(allowed, task.Assignee):
		return fmt.Sprintf("%s is excluded by Allowed profiles under Task board › Dispatch in /settings.", task.Assignee),
			[]Action{dispatch}
	case !shared.GetBool(kanbanconfig.Enabled):
		return "Start tasks is disabled under Task board › Dispatch in /settings, so no local worker can start tasks.",
			[]Action{dispatch}
	}
	reason, err := s.Guard(ctx, task.ID, Ready, shared.GetDuration(kanbanconfig.Cooldown))
	if err != nil {
		return "", nil
	}
	switch reason {
	case "infrastructure_cooldown":
		words := "the last spawn failed internally, so it is waiting for Rate limit pause under Task board › Dispatch in /settings to expire."
		return words, []Action{{Kind: ActionCommand, Label: "Read the log: /kanban log " + task.ID, Command: "log " + task.ID}}
	case "rate_limit_cooldown":
		return "its provider rate-limited the last run, so it is waiting for Rate limit pause under Task board › Dispatch in /settings.", nil
	case "blocker_auth":
		words := fmt.Sprintf("the last failure reported an authentication, quota, or permission error. Fix the profile's credentials in "+
			"/providers, then unassign and reassign to %s to clear the failure.", task.Assignee)
		nobody, back := "assign "+task.ID+" none", "assign "+task.ID+" "+task.Assignee
		return words, []Action{{Kind: ActionCommand, Label: "Fix the profile's sign-in: /providers", Suggested: true, Slash: slashProviders},
			{Kind: ActionCommand, Label: "Then unassign it: /kanban " + nobody, Command: nobody},
			{Kind: ActionCommand, Label: "Then reassign it: /kanban " + back, Command: back}}
	case "recent_success":
		return "it completed less than an hour ago and has not been manually requeued, so it is waiting out the 1h cooldown.", nil
	case "active_pr":
		return "a comment within the last 24h references a pull request and the task has not moved since, pausing dispatch to avoid " +
			"duplicate work.", nil
	}
	return "", nil
}

// symptoms bundles the preloaded task state evaluated by individual health rules.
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

// phantomCards flags tasks with failed completion due to nonexistent created_cards.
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

// unplaced flags imported tasks parked in triage without a local workspace path.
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
	detail := fmt.Sprintf("This task was imported from another machine where it used a %s. Set a local folder with /kanban workspace %s "+
		"dir:<path> or a git repository with /kanban workspace %s worktree:<path>, then run /kanban specify %s.",
		workspaceNoun(f.task.Workspace.Kind), f.task.ID, f.task.ID, f.task.ID)
	actions := []Action{{Kind: ActionWorkspace, Label: "Set directory workspace: /kanban workspace " + f.task.ID + " dir:<path>",
		Suggested: true, Workspace: Dir},
		{Kind: ActionWorkspace, Label: "Set worktree repository: /kanban workspace " + f.task.ID + " worktree:<path>", Workspace: Worktree}}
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

// workspaceNoun returns the display noun for a workspace kind.
func workspaceNoun(kind string) string {
	switch kind {
	case Worktree:
		return "git worktree"
	case Dir:
		return "folder"
	}
	return "scratch folder"
}

// triageModel flags triage tasks when the configured specifier or decomposer helper model is unavailable.
func (f symptoms) triageModel() []Diagnosis {
	if f.task.Status != Triage {
		return nil
	}
	primary, fallback, helper, other, role := f.health.Specifier, f.health.Decomposer, "Task specs", "Task splitting", "specifier"
	helperKey, otherKey := helperSection(kanbanconfig.SpecifyTask), helperSection(kanbanconfig.DecomposeTask)
	path := "Split triage is off, so triage tasks need /kanban specify, which uses the Task specs helper model."
	if f.health.Decompose {
		primary, fallback, helper, other, role = f.health.Decomposer, f.health.Specifier, "Task splitting", "Task specs", "decomposer"
		helperKey, otherKey = otherKey, helperKey
		path = "Split triage is on, so the dispatcher needs the Task splitting helper model (with Task specs as a fallback for " +
			"tasks that are not split)."
	}
	if primary {
		return nil
	}
	actions := []Action{{Kind: ActionCommand, Label: "Pick a model for " + helper + " under Helper models in /settings", Suggested: true,
		Slash: settingsOf(helperKey)}}
	if !fallback {
		actions = append(actions, Action{Kind: ActionCommand, Label: "Or pick a model for " + other + " under Helper models in /settings",
			Slash: settingsOf(otherKey)})
	}
	actions = append(actions, Action{Kind: ActionCommand, Label: "Or add a provider to the planner profile in /providers",
		Slash: slashProviders})
	if !f.health.Decompose {
		actions = append(actions, f.command("Specify manually", "specify "+f.task.ID, false))
	}
	detail := "This task is stuck in triage because no helper model is available. " + path + " Default helper models use the planner " +
		"profile, which does not have any configured providers. Select a helper model in /settings or add a provider to the planner profile in /providers."
	return []Diagnosis{{
		Task:     f.task.ID,
		Kind:     "triage_aux_unavailable",
		Severity: Warning,
		Title:    "Triage " + role + " is missing a usable model",
		Detail:   detail,
		Actions:  actions,
		First:    f.now,
		Last:     f.now,
		Count:    1,
		Data:     map[string]any{"task_id": f.task.ID, "auto_decompose": f.health.Decompose, "primary_helper": helper},
	}}
}

// phantomRefs warns when a completion summary references nonexistent task IDs.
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

// failureLabel returns the short warning label for a run failure outcome, or "" for an outcome that is not a run failure.
func failureLabel(outcome string) string {
	switch outcome {
	case OutcomeSpawnFailed:
		return "spawn"
	case OutcomeTimedOut:
		return "timeout"
	case OutcomeCrashed:
		return "crash"
	}
	return ""
}

// failures flags tasks exceeding the consecutive failure threshold or blocked by a terminal provider error.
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
		if outcome := f.runs[i].Outcome; failureLabel(outcome) != "" {
			recent, run = outcome, f.runs[i].ID
			break
		}
	}
	var actions []Action
	switch {
	case recent == OutcomeSpawnFailed && f.task.Assignee != "":
		actions = append(actions, Action{Kind: ActionCommand, Label: "Check the profile: /profiles", Suggested: true, Slash: slashProfiles},
			Action{Kind: ActionCommand, Label: "Fix the profile's sign-in: /providers", Slash: slashProviders})
	case recent == OutcomeTimedOut || recent == OutcomeCrashed:
		actions = append(actions, f.log())
	}
	actions = append(actions, f.recovery()...)
	severity := Error
	if failures >= threshold*2 {
		severity = Critical
	}
	snippet := strings.TrimSpace(f.task.LastFailure)
	label := cmp.Or(failureLabel(recent), "failure")
	var title, detail string
	switch {
	case terminal:
		title = "Provider rejected this profile's credential or model, blocked after one attempt"
		detail = fmt.Sprintf("The worker's provider call failed with an error a retry cannot fix (revoked or invalid API key, model not "+
			"found), so the dispatcher blocked the task instead of spending the %d-attempt retry budget on it. Full last error:\n\n%s\n\n"+
			"Fix the assignee profile's provider credentials/model, then unblock the task.", limit, snippet)
	case snippet != "":
		title = fmt.Sprintf("Agent %s x%d", label, failures)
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

// crashes flags tasks exceeding the consecutive crash threshold when failures has not fired.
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
	snippet := strings.TrimSpace(failure)
	title := fmt.Sprintf("Agent crashed %dx (no error recorded)", crashes)
	detail := fmt.Sprintf("The last %d runs ended with outcome=crashed but no error text was captured. Check the worker log for more.",
		crashes)
	if snippet != "" {
		title = fmt.Sprintf("Agent crashed %dx", crashes)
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

// reviewDeadlock flags tasks blocked for review while downstream tasks depend on their completion.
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

// openParents warns when a task is running concurrently with incomplete parent dependencies.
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

// stuckBlocked warns when a blocked task receives no comment or unblock within the blocked threshold.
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
	detail := fmt.Sprintf("This task transitioned to blocked %dh ago and has not had any comments or unblock attempts since. Blocked tasks are "+
		"waiting for human input. Check the block reason and either unblock with feedback or answer with a comment.", hours)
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

// cycling warns when a task repeatedly alternates between blocked and unblocked within CycleWindow.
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
		"cause and the worker repeatedly hits the same issue. Review the block reasons in the event history. A different intervention "+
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

// stranded flags assigned ready tasks waiting longer than the stranded threshold.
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
		cause = fmt.Sprintf("no active scheduler for %s claimed it. Check that a scheduler is running and verify Tasks at once / "+
			"Tasks per profile limits under Task board › Dispatch in /settings.", f.task.Assignee)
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
		Detail:   fmt.Sprintf("This task has been ready for %s with no worker claiming it: %s", shown, cause),
		Actions:  actions,
		First:    ready,
		Last:     ready,
		Count:    1,
		Data:     data,
	}}
}

// readySince returns when an assigned unclaimed ready task began waiting, or false if inapplicable.
func (f symptoms) readySince() (time.Time, bool) {
	if f.task.Status != Ready || f.task.Claim != "" || strings.TrimSpace(f.task.Assignee) == "" {
		return time.Time{}, false
	}
	ready := cmp.Or(f.latest(readied...), f.task.Created)
	return ready, !ready.IsZero()
}

// lost flags running tasks with no active lock and no heartbeat within the lost threshold.
func (f symptoms) lost() []Diagnosis {
	if f.task.Status != Running || f.alive {
		return nil
	}
	seen := f.task.Heartbeat
	for _, run := range f.runs {
		if run.ID != f.task.Run {
			continue
		}
		// A hand claim belongs to its holder until its lease runs out, heartbeat or not.
		if run.Lease > 0 && f.now.Before(run.Expires) {
			return nil
		}
		seen = latestOf(seen, run.Heartbeat, run.Started)
	}
	seen = cmp.Or(latestOf(seen, f.task.Started), f.task.Created)
	age, limit := f.now.Sub(seen), f.health.Lost
	if age < limit {
		return nil
	}
	shown := ageText(age)
	detail := fmt.Sprintf("No worker owns this running task and no heartbeat arrived for %s. ", shown)
	if f.dispatching {
		detail += "Wait for the scheduler to requeue it to ready, or check the log and reclaim it manually."
	} else {
		detail += "Start tasks is disabled under Task board › Dispatch in /settings, so the scheduler will not requeue it " +
			"automatically. Check the log and reclaim it manually."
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

// since returns events of kind recorded after the most recent completion or edit.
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

// latest returns the timestamp of the most recent event matching any of kinds.
func (f symptoms) latest(kinds ...string) time.Time {
	var newest time.Time
	for _, event := range f.events {
		if slices.Contains(kinds, event.Kind) {
			newest = latestOf(newest, event.At)
		}
	}
	return newest
}

// refused reports whether the latest circuit-breaker trip since the last transition was a terminal provider error.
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

// recovery returns default reclaim and reassign actions for task warnings.
func (f symptoms) recovery() []Action {
	var actions []Action
	if f.task.Status == Running {
		actions = append(actions, Action{Kind: ActionReclaim, Label: "Reclaim task"})
	}
	return append(actions, Action{Kind: ActionReassign, Label: "Reassign to different profile"})
}

// command builds an Action running /kanban words.
func (f symptoms) command(label, words string, suggested bool) Action {
	return Action{Kind: ActionCommand, Label: label + ": /kanban " + words, Command: words, Suggested: suggested}
}

// log builds a suggested Action to view the task's worker log.
func (f symptoms) log() Action {
	return f.command("Read the log", "log "+f.task.ID, true)
}

// latestOf returns the most recent non-zero timestamp among times.
func latestOf(times ...time.Time) time.Time {
	var newest time.Time
	for _, at := range times {
		if at.After(newest) {
			newest = at
		}
	}
	return newest
}

// ageText formats a duration in minutes or tenths of an hour.
func ageText(age time.Duration) string {
	if age >= time.Hour {
		return fmt.Sprintf("%.1fh", age.Hours())
	}
	return fmt.Sprintf("%dm", int64(age/time.Minute))
}

// ageSeverity escalates severity from warning to error (2x limit) and critical (6x limit).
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

// payloadText returns the string value for key in event.Payload, or empty.
func payloadText(event Event, key string) string {
	text, _ := event.Payload[key].(string)
	return text
}

// payloadFlag reports whether key in event.Payload holds a truthy bool, non-zero number, or non-empty string.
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

// payloadIDs extracts unique non-empty IDs from key across event payloads in order.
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
