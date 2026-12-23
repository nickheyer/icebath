package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default log tail byte limit when invoked from a chat or session.
const chatTail = 3000

// Maximum wait when reporting background specify/decompose outcomes back to the originating session.
const telling = time.Minute

// Supported chat kind values for subscription targets.
var chatKinds = []string{"dm", "group", "channel", "thread"}

// Days of events and logs a cleanup keeps when it is not told otherwise.
const keptDays = 30

// planner returns the configured planner profile if present locally, or profile.Default otherwise.
func (v *Verbs) planner() string {
	if name := strings.TrimSpace(v.config.GetString(kanbanconfig.Planner)); name != "" && v.config.Exists(name) {
		return name
	}
	return profile.Default
}

// allowed formats the sorted raw allowed-profile names (preserving ${VAR} references), or "any" when unrestricted.
func (v *Verbs) allowed() string {
	names := strs.Unique(cast.ToStringSlice(v.config.Written(kanbanconfig.Profiles)))
	if len(names) == 0 {
		return "any"
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// said formats a setting's raw configured value without expanding environment variable references.
func (v *Verbs) said(key string) string {
	_, setting, _ := v.config.Setting(key)
	return setting.Say(v.config.Written(key))
}

// session loads the session referenced by from, returning nil if unset or deleted.
func (v *Verbs) session(ctx context.Context, from From) (*sessionsv1.Session, error) {
	if from.Session == "" {
		return nil, nil
	}
	store, err := v.host.Store(v.boards.Settings(from.Profile))
	if err != nil {
		return nil, err
	}
	session, err := store.Get(ctx, from.Session)
	if errors.Is(err, sessions.ErrNotFound) {
		return nil, nil
	}
	return session, err
}

// place resolves the notification target (gateway chat or local session) for a command origin.
func (v *Verbs) place(ctx context.Context, from From) (board.Subscription, bool, error) {
	session, err := v.session(ctx, from)
	if err != nil || session == nil {
		return board.Subscription{}, false, err
	}
	sub := board.Subscription{Profile: cmp.Or(session.GetProfile(), from.Profile)}
	// Follow gateway chat sessions in their chat, and local sessions in the session itself.
	if peer, surface := session.GetPeer(), sessions.Surface(session); peer.GetChatId() != "" && !access.Local(surface) {
		// Extract the workspace or guild scope ID from the serialized peer origin JSON when available.
		var origin struct {
			Scope string `json:"scope_id"`
		}
		json.Unmarshal([]byte(peer.GetOrigin()), &origin)
		sub.Place, sub.Chat, sub.Thread, sub.Kind, sub.Person, sub.Scope, sub.Mode = surface, peer.GetChatId(),
			peer.GetThreadId(), peer.GetChatType(), peer.GetUserId(), origin.Scope, board.ModeBoth
		return sub, true, nil
	}
	sub.Place, sub.Chat, sub.Mode = board.PlaceSession, from.Session, board.ModeNotify
	return sub, true, nil
}

// follow subscribes the originating chat or session to task updates if enabled in profile settings.
func (v *Verbs) follow(ctx context.Context, from From, store *board.Store, task string) bool {
	if !v.boards.Settings(from.Profile).GetBool(kanbanconfig.Follow) {
		return false
	}
	sub, ok, err := v.place(ctx, from)
	if err == nil && ok {
		sub.Task, sub.By = task, tools.AuthorOf(ctx)
		_, err = store.Subscribe(ctx, sub)
	}
	if err != nil {
		log.Warn().Str("board", store.Slug()).Str("task", task).Err(err).Msg("Failed to subscribe originating chat or session to task")
		return false
	}
	return ok
}

// tell reports asynchronous command output back to the originating chat, session, or profile notices.
func (v *Verbs) tell(ctx context.Context, from From, text string) {
	sub, ok, err := v.place(ctx, from)
	switch {
	case err != nil:
		log.Debug().Str("session", from.Session).Err(err).
			Msg("Failed to resolve origin for /kanban command result")
	case ok && sub.Place != board.PlaceSession:
		address := sub.Place + ":" + sub.Chat
		if sub.Thread != "" {
			address += ":" + sub.Thread
		}
		settled := func(problems string) {
			if problems != "" {
				log.Warn().Str("address", address).Str("problems", problems).
					Msg("Failed to deliver /kanban command result to chat")
			}
		}
		v.host.Deliver(nil, v.boards.Settings(sub.Profile), address, runner.Delivery{Title: "Task board", Text: text, Source: board.Source,
			Bare: true}, settled)
		return
	case ok:
		err := v.host.Note(ctx, from.Session, text)
		if err == nil {
			return
		}
		log.Debug().Str("session", from.Session).Err(err).
			Msg("Failed to record /kanban command result in session")
	}
	v.host.Tell(v.boards.Settings(from.Profile), text)
}

// initialized describes a board whose database is ready: the file, the profiles that can take tasks, whether this server starts ready
// tasks and how often, and why ready tasks of those profiles would wait.
type initialized struct {
	file        string
	profiles    []string
	dispatching bool
	interval    string
	waits       []string
}

// initializedOf describes board slug, whose store the caller opened.
func (v *Verbs) initializedOf(slug string) initialized {
	out := initialized{file: v.file(slug), profiles: v.boards.Profiles(), dispatching: v.config.GetBool(kanbanconfig.Enabled),
		interval: v.said(kanbanconfig.Interval)}
	for _, name := range out.profiles {
		if why := v.dispatcher.Presence(name); why != "" && !slices.Contains(out.waits, why) {
			out.waits = append(out.waits, why)
		}
	}
	return out
}

// initText describes an initialized board.
func initText(ready initialized) string {
	lines := []string{"Kanban DB initialized at " + ready.file, "",
		fmt.Sprintf("Discovered %d profile(s) on disk. Any of these can be an --assignee:", len(ready.profiles))}
	for _, name := range ready.profiles {
		lines = append(lines, "  "+name)
	}
	if ready.dispatching {
		lines = append(lines, "", fmt.Sprintf("Every icebath server starts ready tasks for its profiles every %s. "+
			"Run /kanban dispatch to check now.", ready.interval))
	}
	for _, why := range ready.waits {
		lines = append(lines, "", "⚠ "+why)
	}
	return strings.Join(lines, "\n")
}

// prepare initializes the board database if needed and reports available assignee profiles and dispatch status.
func (v *Verbs) prepare(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	return initText(v.initializedOf(c.slug)), nil
}

// swept is the outcome of specifying or decomposing triage tasks: the outcomes when the caller waited, with each task's title before,
// the tasks handed to background work otherwise, and the triage tasks left alone because an import parked them.
type swept struct {
	outcomes []triage.Outcome
	before   map[string]string
	pending  []string
	parked   []string
}

// sweep specifies or decomposes (work) triage task ids, or with all every triage task (of tenant when it is set) an import did not
// park. With wait it returns the outcomes, and otherwise it starts the work in the background and tells from of the outcomes.
func (v *Verbs) sweep(ctx context.Context, from From, store *board.Store, work string, ids []string, all bool, tenant, author string,
	wait bool) (swept, error) {
	switch {
	case all && len(ids) > 0:
		return swept{}, misuse("Name one task or every triage task, not both.")
	case !all && len(ids) != 1:
		return swept{}, misuse("Name one task, or every triage task.")
	}
	var out swept
	pending := ids
	if all {
		triaged, err := v.plans.Pending(ctx, store, tenant)
		if err != nil {
			return swept{}, err
		}
		pending = nil
		// Imported tasks with unmapped remote paths wait for a local workspace assignment.
		for _, id := range triaged {
			if held, err := store.Parked(ctx, id); err == nil && held {
				out.parked = append(out.parked, id)
				continue
			}
			pending = append(pending, id)
		}
	}
	if len(pending) == 0 {
		return out, nil
	}
	if wait {
		out.before = map[string]string{}
		for i, id := range pending {
			outcome, title, err := v.plan(ctx, store, work, id, author)
			if err != nil {
				return swept{}, errors.New(left(work, pending[i:], unlocked(ctx, err, "the request ended first")))
			}
			outcome.Task = cmp.Or(outcome.Task, id)
			out.outcomes, out.before[id] = append(out.outcomes, outcome), title
		}
		return out, nil
	}
	if !all {
		task, err := store.Task(ctx, pending[0])
		switch {
		case errors.Is(err, board.ErrNoTask):
			return swept{}, v.gone(ctx, store, "no such task: "+pending[0], pending[0])
		case err != nil:
			return swept{}, err
		case task.Status != board.Triage:
			return swept{}, &declined{text: fmt.Sprintf("Task %s is %s. Only triage tasks can be specified or decomposed.", task.ID,
				task.Status), cause: &board.Refusal{Kind: board.RefusedState, Message: "task is not in triage"}}
		}
	}
	v.start(from, store, work, pending, author)
	out.pending = pending
	return out, nil
}

// sweepText describes a sweep for its caller. tenant is the tenant asked for.
func sweepText(work, tenant string, all bool, out swept) string {
	if len(out.outcomes) > 0 {
		lines := make([]string, len(out.outcomes))
		for i, outcome := range out.outcomes {
			lines[i] = outcomeOf(work, outcome.Task, out.before[outcome.Task], outcome)
		}
		if len(out.parked) > 0 {
			lines = append(lines, parkedText(out.parked))
		}
		return strings.Join(lines, "\n")
	}
	if len(out.pending) == 0 {
		switch {
		case len(out.parked) > 0:
			return parkedText(out.parked)
		case tenant != "":
			return fmt.Sprintf("No triage tasks for tenant '%s'.", tenant)
		}
		return "No triage tasks."
	}
	more := ""
	if len(out.parked) > 0 {
		more = "\n" + parkedText(out.parked)
	}
	switch {
	case work == "specify" && all:
		return fmt.Sprintf("Specifying %d task(s)...", len(out.pending)) + more
	case work == "specify":
		return fmt.Sprintf("Specifying %s. It moves automatically when done.", out.pending[0])
	case all:
		return fmt.Sprintf("Decomposing %d task(s)...", len(out.pending)) + more
	}
	return fmt.Sprintf("Decomposing %s. Its subtasks appear on the board when created.", out.pending[0])
}

// specify runs helper specification on one or all eligible triage tasks.
func (v *Verbs) specify(c *call) (string, error) {
	return v.sweeping(c, "specify")
}

// decompose runs helper decomposition on one or all eligible triage tasks.
func (v *Verbs) decompose(c *call) (string, error) {
	return v.sweeping(c, "decompose")
}

// sweeping runs specify or decompose for a slash verb, synchronously for --json and in the background otherwise.
func (v *Verbs) sweeping(c *call, work string) (string, error) {
	all, tenant := c.Has("all"), c.Value("tenant")
	out, err := v.sweep(c.ctx, c.from, c.store, work, c.Words, all, tenant, c.actor(), c.Has("json"))
	if err != nil {
		return "", c.usage(err)
	}
	if !c.Has("json") {
		return sweepText(work, tenant, all, out), nil
	}
	if len(out.outcomes) == 0 {
		counted := "specified"
		if work == "decompose" {
			counted = "decomposed"
		}
		return jsonText(object{{counted, 0}, {"total", 0}})
	}
	var results []object
	done := 0
	for _, outcome := range out.outcomes {
		if outcome.OK {
			done++
		}
		result := object{{"task_id", outcome.Task}, {"ok", outcome.OK}, {"reason", outcome.Reason}}
		if work == "decompose" {
			var children any
			if len(outcome.Children) > 0 {
				children = outcome.Children
			}
			result = append(result, pair{"fanout", outcome.OK && len(outcome.Children) > 0}, pair{"child_ids", children})
		}
		results = append(results, append(result, pair{"new_title", strs.Nullable(outcome.Title)}))
	}
	text, err := jsonText(oneOrMany(results))
	switch {
	case err != nil:
		return "", err
	case done == 0 || !all && done < len(out.outcomes):
		return "", errors.New(text)
	}
	return text, nil
}

// parkedText formats the operator message for imported tasks skipped because their workspace paths belong to another host.
func parkedText(ids []string) string {
	return fmt.Sprintf("Left in triage because import parked them with a remote workspace path: %s. Point each at "+
		"a local directory with /kanban workspace <id> dir:<path> or worktree:<path> first.", strs.And(ids))
}

// start runs specify or decompose sequentially in the background under the triage lock and reports results back to the caller.
func (v *Verbs) start(from From, store *board.Store, work string, pending []string, author string) {
	v.host.Go(v.planner(), func(ctx context.Context) {
		var lines []string
		for i, id := range pending {
			outcome, title, err := v.plan(ctx, store, work, id, author)
			if err != nil {
				lines = append(lines, left(work, pending[i:], unlocked(ctx, err, "icebath stopped first")))
				break
			}
			lines = append(lines, outcomeOf(work, id, title, outcome))
		}
		told, cancel := context.WithTimeout(context.WithoutCancel(ctx), telling)
		defer cancel()
		v.tell(told, from, strings.Join(lines, "\n"))
	})
}

// plan runs specify or decompose for one task under the board's triage lock and returns the outcome and initial title.
func (v *Verbs) plan(ctx context.Context, store *board.Store, work, id, author string) (triage.Outcome, string, error) {
	release, err := fsx.Lock(ctx, filepath.Join(store.Folder(), "triage.lock"), -1)
	if err != nil {
		return triage.Outcome{}, "", err
	}
	defer release()
	// Read the original title for retitle reporting. The helper validates the task itself.
	before, _ := store.Task(ctx, id)
	if work == "decompose" {
		return v.plans.Decompose(ctx, store, id, author), before.Title, nil
	}
	return v.plans.Specify(ctx, store, id, author), before.Title, nil
}

// unlocked formats a triage lock acquisition failure, distinguishing context cancellation from other errors.
func unlocked(ctx context.Context, err error, ended string) string {
	if ctx.Err() != nil {
		return ended
	}
	return "the board's triage lock could not be acquired: " + strings.TrimSuffix(strs.Line(err.Error()), ".")
}

// left formats the summary line for triage tasks skipped after a triage lock failure.
func left(work string, ids []string, why string) string {
	done := "specified"
	if work == "decompose" {
		done = "decomposed"
	}
	if len(ids) > 1 {
		return fmt.Sprintf("%s were not %s because %s. They remain in triage.", strs.And(ids), done, why)
	}
	return fmt.Sprintf("%s was not %s because %s. It remains in triage.", strs.And(ids), done, why)
}

// outcomeOf formats a single triage outcome line for user output.
func outcomeOf(work, id, title string, outcome triage.Outcome) string {
	retitled := ""
	if outcome.Title != "" && outcome.Title != title {
		retitled = ", retitled: '" + outcome.Title + "'"
	}
	switch {
	case !outcome.OK:
		return fmt.Sprintf("kanban: %s %s: %s", work, id, outcome.Reason)
	case work == "decompose" && len(outcome.Children) > 0:
		return fmt.Sprintf("Decomposed %s → %d children (%s), root promoted to todo", id, len(outcome.Children),
			strings.Join(outcome.Children, ", "))
	case work == "decompose":
		return "Specified " + id + " → todo (no fanout)" + retitled
	}
	return "Specified " + id + " → todo" + retitled
}

// stats returns board task counts by status and assignee plus oldest ready task age.
func (v *Verbs) stats(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	counted, err := c.store.Stats(c.ctx)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		var oldest any
		if counted.ByStatus[board.Ready] > 0 {
			oldest = int64(counted.OldestReady / time.Second)
		}
		return jsonText(object{{"by_status", counted.ByStatus}, {"by_assignee", counted.ByAssignee}, {"oldest_ready_age_seconds", oldest},
			{"now", time.Now().Unix()}})
	}
	lines := []string{"By status:"}
	for _, column := range board.Columns {
		lines = append(lines, fmt.Sprintf("  %-8s  %d", column.Key, counted.ByStatus[column.Key]))
	}
	if len(counted.ByAssignee) > 0 {
		lines = append(lines, "", "By assignee:")
		for _, who := range slices.Sorted(maps.Keys(counted.ByAssignee)) {
			lines = append(lines, fmt.Sprintf("  %-20s  %s", who, tally(counted.ByAssignee[who], "")))
		}
	}
	if counted.ByStatus[board.Ready] > 0 {
		lines = append(lines, "", fmt.Sprintf("Oldest ready task age: %ds", int64(counted.OldestReady/time.Second)))
	}
	return strings.Join(lines, "\n"), nil
}

// assignees lists local profiles and task assignees with their status counts.
func (v *Verbs) assignees(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	found, err := c.store.Assignees(c.ctx)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		out := make([]object, len(found))
		for i, assignee := range found {
			out[i] = object{{"name", assignee.Name}, {"on_disk", assignee.OnDisk}, {"counts", assignee.Counts}}
		}
		return jsonText(out)
	}
	if len(found) == 0 {
		return "(no profiles yet)", nil
	}
	lines := []string{fmt.Sprintf("%-20s  %-8s  COUNTS", "NAME", "ON DISK")}
	for _, assignee := range found {
		here := "no"
		if assignee.OnDisk {
			here = "yes"
		}
		lines = append(lines, fmt.Sprintf("%-20s  %-8s  %s", assignee.Name, here, tally(assignee.Counts, "(idle)")))
	}
	return strings.Join(lines, "\n"), nil
}

// diagnosed holds the active diagnostics of a board grouped by task in urgency order, with the tasks read for them and the count.
type diagnosed struct {
	order   []string
	grouped map[string][]board.Diagnosis
	tasks   map[string]board.Task
	count   int
}

// diagnosedOf returns the active diagnostics of the board, or of task when it is set, at severity or above. named is the field or option
// a refusal names.
func (v *Verbs) diagnosedOf(ctx context.Context, store *board.Store, task, severity, named string) (diagnosed, error) {
	severity = strings.ToLower(strings.TrimSpace(severity))
	floor := slices.Index(severities, severity)
	if severity != "" && floor < 0 {
		return diagnosed{}, misuse("%s must be %s, not %s.", named, strs.Or(severities), strs.Typed(severity))
	}
	diagnoses, err := store.Diagnose(ctx, task, v.plans.Health())
	switch {
	case errors.Is(err, board.ErrNoTask):
		return diagnosed{}, v.gone(ctx, store, "no such task: "+task, task)
	case err != nil:
		return diagnosed{}, err
	}
	out := diagnosed{grouped: map[string][]board.Diagnosis{}, tasks: map[string]board.Task{}}
	for _, diagnosis := range diagnoses {
		if slices.Index(severities, diagnosis.Severity) < floor {
			continue
		}
		if _, seen := out.grouped[diagnosis.Task]; !seen {
			out.order = append(out.order, diagnosis.Task)
		}
		out.grouped[diagnosis.Task] = append(out.grouped[diagnosis.Task], diagnosis)
		out.count++
	}
	// List the queried task even without diagnostics, unless a severity filtered them out.
	if task != "" && severity == "" && len(out.order) == 0 {
		out.order = []string{task}
	}
	for _, id := range out.order {
		if found, err := store.Task(ctx, id); err == nil {
			out.tasks[id] = found
		}
	}
	return out, nil
}

// diagnostics lists board task diagnostics filtered by optional severity and task ID.
func (v *Verbs) diagnostics(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	found, err := v.diagnosedOf(c.ctx, c.store, c.Value("task"), c.Value("severity"), "--severity")
	if err != nil {
		return "", c.usage(err)
	}
	if c.Has("json") {
		rows := make([]object, 0, len(found.order)+1)
		for _, id := range found.order {
			row := object{{"task_id", id}}
			if task, ok := found.tasks[id]; ok {
				row = append(row, pair{"title", task.Title}, pair{"status", task.Status}, pair{"assignee", strs.Nullable(task.Assignee)})
			}
			warnings := make([]object, len(found.grouped[id]))
			for i, diagnosis := range found.grouped[id] {
				warnings[i] = diagnosisDict(diagnosis)
			}
			rows = append(rows, append(row, pair{"diagnostics", warnings}))
		}
		return jsonText(append(rows, object{{"task_id", nil}, {"dispatch_profiles", v.allowed()}, {"diagnostics", []object{}}}))
	}
	lines := []string{"Allowed profiles: " + v.allowed()}
	if found.count == 0 {
		return strings.Join(append(lines, "No active diagnostics on this board."), "\n"), nil
	}
	lines = append(lines, fmt.Sprintf("%d active diagnostic(s) across %d task(s):", found.count, len(found.order)))
	for _, id := range found.order {
		status, assignee, title := "?", "(unassigned)", "(untitled)"
		if task, ok := found.tasks[id]; ok {
			status, assignee, title = cmp.Or(task.Status, status), cmp.Or(task.Assignee, assignee), cmp.Or(task.Title, title)
		}
		lines = append(lines, "", fmt.Sprintf("  %s  %-8s  @%-18s  %s", id, status, assignee, title))
		lines = append(lines, warned(found.grouped[id], "    ", true)...)
	}
	return strings.Join(lines, "\n"), nil
}

// runsOf returns every attempt of task id and those with outcome (all of them when outcome is empty). named is the field or option a
// refusal names.
func (v *Verbs) runsOf(ctx context.Context, store *board.Store, id, outcome, named string) ([]board.Run, []board.Run, error) {
	if _, err := store.Task(ctx, id); errors.Is(err, board.ErrNoTask) {
		return nil, nil, v.gone(ctx, store, "no such task: "+id, id)
	} else if err != nil {
		return nil, nil, err
	}
	every, err := store.Runs(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	kept, err := outcomesOf(every, outcome, named)
	if err != nil {
		return nil, nil, err
	}
	return every, kept, nil
}

// runs lists attempt runs for a task, optionally filtered by outcome.
func (v *Verbs) runs(c *call) (string, error) {
	id, err := c.One("Specify the task to list runs for.")
	if err != nil {
		return "", err
	}
	every, attempts, err := v.runsOf(c.ctx, c.store, id, c.Value("outcome"), "--outcome")
	if err != nil {
		return "", c.usage(err)
	}
	if c.Has("json") {
		out := make([]object, len(attempts))
		for i, run := range attempts {
			out[i] = runDict(run, true)
		}
		return jsonText(out)
	}
	if len(attempts) == 0 {
		return fmt.Sprintf("(no runs yet for %s)", id), nil
	}
	lines := []string{fmt.Sprintf("%-3s  %-12s  %-16s  %8s  STARTED", "#", "OUTCOME", "PROFILE", "ELAPSED")}
	for _, run := range attempts {
		ended, outcome := run.Ended, run.Outcome
		if ended.IsZero() {
			ended, outcome = time.Now(), cmp.Or(outcome, "(running)")
		}
		number := slices.IndexFunc(every, func(one board.Run) bool { return one.ID == run.ID }) + 1
		lines = append(lines, fmt.Sprintf("%3d  %-12s  %-16s  %8s  %s", number, outcome, cmp.Or(run.Profile, "-"), took(ended.Sub(run.Started)),
			when(run.Started)))
		if run.Summary != "" {
			lines = append(lines, indented("     → ", run.Summary))
		}
		if run.Error != "" {
			lines = append(lines, indented("     ✖ ", run.Error))
		}
	}
	return strings.Join(lines, "\n"), nil
}

// logged is a worker log: its text, the size of the whole log in bytes, and whether the text is only its end.
type logged struct {
	text      string
	size      int64
	truncated bool
}

// logOf returns the worker log of task id, only its last tail bytes when tail is positive.
func (v *Verbs) logOf(ctx context.Context, store *board.Store, id string, tail int) (logged, error) {
	if tail < 0 {
		return logged{}, misuse("The tail must be 0 (the whole log) or a positive byte count.")
	}
	if _, err := store.Task(ctx, id); errors.Is(err, board.ErrNoTask) {
		return logged{}, v.gone(ctx, store, "no such task: "+id, id)
	} else if err != nil {
		return logged{}, err
	}
	text, err := store.Log(id, tail)
	switch {
	case err != nil:
		return logged{}, err
	case text == "":
		return logged{}, &lost{text: fmt.Sprintf("Task %s has no log yet because it has not started.", id)}
	}
	out := logged{text: text}
	if info, err := os.Stat(store.LogPath(id)); err == nil {
		out.size = info.Size()
	}
	out.truncated = tail > 0 && out.size > int64(tail)
	return out, nil
}

// log returns the worker log for a task, defaulting to the last chatTail bytes in chat or session contexts.
func (v *Verbs) log(c *call) (string, error) {
	id, err := c.One("Specify the task to read the log for.")
	if err != nil {
		return "", err
	}
	tail, given, err := c.number("tail")
	switch {
	case err != nil:
		return "", err
	case tail < 0:
		return "", c.Wrong("--tail requires a non-negative byte count.")
	case !given && c.from.Chat:
		tail = chatTail
	}
	read, err := v.logOf(c.ctx, c.store, id, tail)
	if err != nil {
		return "", c.usage(err)
	}
	if !given && c.from.Chat && read.truncated {
		return fmt.Sprintf("(log tail for %s, run /kanban log %s --tail N to show the last N bytes)\n%s", id, id,
			strings.TrimRight(read.text, "\n")), nil
	}
	return strings.TrimRight(read.text, "\n"), nil
}

// contextOf returns the context given to the worker of task id.
func (v *Verbs) contextOf(ctx context.Context, store *board.Store, id string) (string, error) {
	text, err := store.Context(ctx, id)
	if errors.Is(err, board.ErrNoTask) {
		return "", v.gone(ctx, store, "no such task: "+id, id)
	}
	return text, err
}

// context prints the pre-rendered worker context for a task.
func (v *Verbs) context(c *call) (string, error) {
	id, err := c.One("Specify the task to show the worker context for.")
	if err != nil {
		return "", err
	}
	return v.contextOf(c.ctx, c.store, id)
}

// events lists board or task events filtered by kind, assignee, tenant, cursor, and limit.
func (v *Verbs) events(c *call) (string, error) {
	if len(c.Words) > 1 {
		return "", c.Wrong("Specify one task, or omit it for all board events.")
	}
	query := board.EventQuery{Assignee: c.Value("assignee"), Tenant: c.Value("tenant")}
	if len(c.Words) == 1 {
		query.Task = c.Words[0]
		if _, err := c.store.Task(c.ctx, query.Task); errors.Is(err, board.ErrNoTask) {
			return "", v.gone(c.ctx, c.store, "no such task: "+query.Task, query.Task)
		} else if err != nil {
			return "", err
		}
	}
	kinds, err := board.KindsOf(strings.Split(c.Value("kinds"), ","))
	if err != nil {
		return "", c.Wrong(err.Error())
	}
	query.Kinds = kinds
	after, since, err := c.number("after")
	switch {
	case err != nil:
		return "", err
	case since && after < 0:
		return "", c.Wrong("--after requires a non-negative event ID.")
	}
	limit, given, err := c.number("limit")
	switch {
	case err != nil:
		return "", err
	case given && limit < 1:
		return "", c.Wrong("--limit requires a positive event count.")
	}
	query.After, query.Limit = int64(after), limit
	happened, _, err := c.store.Events(c.ctx, query)
	if err != nil {
		return "", err
	}
	if len(happened) == 0 {
		if since {
			return fmt.Sprintf("(no events after %d)", after), nil
		}
		return "(no events yet)", nil
	}
	lines := make([]string, len(happened))
	for i, event := range happened {
		lines[i] = fmt.Sprintf("[%s] %-10s %-18s (@%s)%s", when(event.At), event.Task, event.Kind, cmp.Or(event.Assignee, "-"),
			carried(event.Payload))
	}
	return strings.Join(lines, "\n"), nil
}

// aim names where a subscription delivers: a chat (app and chat, with thread, kind, user and scope) or a session, owned by owner. An
// aim with nothing set names the caller's own chat or session.
type aim struct {
	app, chat, thread, kind, user, scope, session, owner string
}

// aimOf reads the subscription target options of a slash verb.
func (c *call) aimOf() aim {
	return aim{app: c.Value("app"), chat: c.Value("chat"), thread: c.Value("thread"), kind: c.Value("kind"), user: c.Value("user"),
		scope: c.Value("scope"), session: c.Value("session"), owner: c.Value("owner")}
}

// target resolves the chat or session a names, or the caller's own chat or session when a names nothing, with where it is for a
// sentence. An empty where means the caller has no chat or session of its own.
func (v *Verbs) target(ctx context.Context, from From, a aim) (board.Subscription, string, error) {
	app, chat, session, thread := strings.ToLower(strings.TrimSpace(a.app)), strings.TrimSpace(a.chat), strings.TrimSpace(a.session),
		strings.TrimSpace(a.thread)
	kind, person, scope, owner := strings.ToLower(strings.TrimSpace(a.kind)), strings.TrimSpace(a.user), strings.TrimSpace(a.scope),
		strings.TrimSpace(a.owner)
	as := cmp.Or(owner, strings.TrimSpace(from.Profile), profile.Default)
	switch {
	case owner != "" && !v.config.Exists(as):
		return board.Subscription{}, "", misuse("The owner names profile %s, which does not exist. Manage profiles in /profiles.", as)
	case app == "" && chat == "" && session == "" && thread == "" && kind == "" && person == "" && scope == "" && owner == "":
		sub, ok, err := v.place(ctx, from)
		switch {
		case err != nil:
			return board.Subscription{}, "", err
		case !ok:
			return board.Subscription{}, "", nil
		}
		return sub, "here", nil
	case from.Chat:
		return board.Subscription{}, "", errors.New("In a session or chat, /kanban can only subscribe the current target and rejects " +
			"--app, --chat, --thread, --kind, --user, --scope, --owner, and --session.")
	case session != "" && (app != "" || chat != "" || thread != "" || kind != "" || person != "" || scope != ""):
		return board.Subscription{}, "", misuse("Name either an app and a chat, or a session, not both. A user and a scope apply to " +
			"chat targets only.")
	case session != "":
		if err := v.host.Check(v.boards.Settings(as), "session:"+session); err != nil {
			return board.Subscription{}, "", err
		}
		sub := board.Subscription{Place: board.PlaceSession, Chat: session, Profile: as, Mode: board.ModeNotify}
		return sub, "in session " + session, nil
	case app == "" || chat == "":
		return board.Subscription{}, "", misuse("Name an app and a chat, such as --app telegram --chat 123456.")
	case app == board.PlaceSession:
		return board.Subscription{}, "", misuse("Name a session instead of the app session.")
	case kind != "" && !slices.Contains(chatKinds, kind):
		return board.Subscription{}, "", misuse("The chat kind must be %s, not %s.", strs.Or(chatKinds), strs.Typed(kind))
	}
	address := app + ":" + chat
	if thread != "" {
		address += ":" + thread
	}
	if err := v.host.Check(v.boards.Settings(as), address); err != nil {
		return board.Subscription{}, "", err
	}
	return board.Subscription{Place: app, Chat: chat, Thread: thread, Kind: kind, Person: person, Scope: scope, Profile: as,
		Mode: board.ModeNotify}, fmt.Sprintf("in %s chat %s", app, chat), nil
}

// subscribed subscribes the target a names (the caller's own chat or session when a names nothing) to task id, delivering with mode
// (notify when empty).
func (v *Verbs) subscribed(ctx context.Context, from From, store *board.Store, id string, a aim, mode string) (string, error) {
	sub, where, err := v.target(ctx, from, a)
	switch {
	case err != nil:
		return "", err
	case where == "":
		return "", misuse("No active chat or session to subscribe. Run /kanban subscribe in the target chat or session, or name an app " +
			"and a chat, or a session.")
	}
	sub.Task, sub.By = id, tools.AuthorOf(ctx)
	if mode = strings.TrimSpace(mode); mode != "" {
		sub.Mode = mode
	}
	_, err = store.Subscribe(ctx, sub)
	switch {
	case errors.Is(err, board.ErrNoTask):
		return "", v.gone(ctx, store, "no such task: "+id, id)
	case err != nil:
		return "", err
	}
	return fmt.Sprintf("Subscribed to %s %s.", id, where), nil
}

// subscribe subscribes a chat or session to updates for a task.
func (v *Verbs) subscribe(c *call) (string, error) {
	id, err := c.One("Specify the task to subscribe to.")
	if err != nil {
		return "", err
	}
	said, err := v.subscribed(c.ctx, c.from, c.store, id, c.aimOf(), c.Value("mode"))
	return said, c.usage(err)
}

// subscriptionsOf lists the subscriptions of task id, or of the whole board when id is empty, keeping only the caller's own chat for a
// limited caller.
func (v *Verbs) subscriptionsOf(ctx context.Context, from From, store *board.Store, id string) ([]board.Subscription, error) {
	follows, err := store.Subscriptions(ctx, id, nil)
	if err != nil {
		return nil, err
	}
	if from.Limited {
		here, ok, err := v.place(ctx, from)
		if err != nil {
			return nil, err
		}
		follows = slices.DeleteFunc(follows, func(sub board.Subscription) bool {
			return !ok || sub.Place != here.Place || sub.Chat != here.Chat || sub.Thread != here.Thread
		})
	}
	return follows, nil
}

// subscriptions lists task subscriptions, restricting gateway-limited callers to their own chat.
func (v *Verbs) subscriptions(c *call) (string, error) {
	if len(c.Words) > 1 {
		return "", c.Wrong("Specify one task, or omit it for all subscriptions.")
	}
	task := ""
	if len(c.Words) == 1 {
		task = c.Words[0]
	}
	follows, err := v.subscriptionsOf(c.ctx, c.from, c.store, task)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		out := make([]object, len(follows))
		for i, sub := range follows {
			out[i] = object{{"task_id", sub.Task}, {"platform", sub.Place}, {"chat_id", sub.Chat}, {"thread_id", sub.Thread},
				{"user_id", strs.Nullable(sub.Person)}, {"chat_type", strs.Nullable(sub.Kind)}, {"notifier_profile", strs.Nullable(sub.Profile)},
				{"delivery_mode", sub.Mode}, {"created_at", seconds(sub.Created)}, {"last_event_id", sub.Seen},
				{"last_ping_event_id", sub.Pinged}, {"scope", strs.Nullable(sub.Scope)}, {"failures", sub.Failures}}
		}
		return jsonText(out)
	}
	if len(follows) == 0 {
		return "(no subscriptions)", nil
	}
	lines := make([]string, len(follows))
	for i, sub := range follows {
		thread, extras := "", ""
		if sub.Thread != "" {
			thread = ":" + sub.Thread
		}
		if sub.Profile != "" {
			extras += "  owner=" + sub.Profile
		}
		if sub.Kind != "" && sub.Kind != "dm" {
			extras += "  chat_type=" + sub.Kind
		}
		if sub.Mode != "" && sub.Mode != board.ModeNotify {
			extras += "  mode=" + sub.Mode
		}
		lines[i] = fmt.Sprintf("  %-10s  %s:%s%s  (since event %d)%s", sub.Task, sub.Place, sub.Chat, thread, sub.Seen, extras)
	}
	return strings.Join(lines, "\n"), nil
}

// unsubscribed removes the subscription of the target a names (the caller's own chat or session when a names nothing) to task id.
func (v *Verbs) unsubscribed(ctx context.Context, from From, store *board.Store, id string, a aim) (string, error) {
	sub, where, err := v.target(ctx, from, a)
	switch {
	case err != nil:
		return "", err
	case where == "":
		return "", &lost{text: fmt.Sprintf("This target is not subscribed to %s.", id)}
	}
	removed, err := store.Unsubscribe(ctx, id, sub.Place, sub.Chat, sub.Thread)
	switch {
	case err != nil:
		return "", err
	case !removed && where == "here":
		return "", &lost{text: fmt.Sprintf("This target is not subscribed to %s.", id)}
	case !removed:
		return "", &lost{text: fmt.Sprintf("Task %s has no subscription %s.", id, where)}
	}
	return fmt.Sprintf("Unsubscribed from %s %s.", id, where), nil
}

// unsubscribe removes a task subscription for the current or specified chat or session.
func (v *Verbs) unsubscribe(c *call) (string, error) {
	id, err := c.One("Specify the task to unsubscribe from.")
	if err != nil {
		return "", err
	}
	said, err := v.unsubscribed(c.ctx, c.from, c.store, id, c.aimOf())
	return said, c.usage(err)
}

// dispatched runs one dispatch pass on board slug, or a dry run, starting at most most tasks (0 uses the settings) and blocking a task
// after limit consecutive failures (0 uses the Failure limit setting). It returns what the pass did and the stalled-board warning.
func (v *Verbs) dispatched(ctx context.Context, slug string, dry bool, most, limit int) (dispatch.Result, string, error) {
	switch {
	case most < 0:
		return dispatch.Result{}, "", misuse("The most tasks a pass starts must be 0 (the settings) or more.")
	case limit < 0:
		return dispatch.Result{}, "", misuse("The failure limit must be 0 (the Failure limit setting) or more.")
	}
	result, err := v.dispatcher.Pass(ctx, slug, dry, most, limit)
	if err != nil {
		return dispatch.Result{}, "", err
	}
	return result, v.dispatcher.Stuck(slug), nil
}

// fallback returns the Fallback profile setting as written.
func (v *Verbs) fallback() string {
	return strings.TrimSpace(cast.ToString(v.config.Written(kanbanconfig.DefaultAssignee)))
}

// dispatchText describes a dispatch pass.
func (v *Verbs) dispatchText(result dispatch.Result, stuck string, dry bool) string {
	var lines []string
	count := func(label string, n int) {
		lines = append(lines, fmt.Sprintf("%-13s %d", label, n))
	}
	// Format a count row followed by the affected task IDs if non-empty.
	listed := func(label, outcome string, n int) {
		count(label, n)
		if ended := result.Ended[outcome]; len(ended) > 0 {
			lines = append(lines, "  "+strings.Join(ended, ", "))
		}
	}
	count("Reclaimed:", result.Reclaimed)
	listed("Crashed:", board.OutcomeCrashed, result.Crashed)
	listed("Timed out:", board.OutcomeTimedOut, result.TimedOut)
	listed("Stale:", board.OutcomeStale, result.Stale)
	listed("Auto-blocked:", board.OutcomeGaveUp, result.GaveUp)
	count("Promoted:", result.Promoted)
	for _, also := range []struct {
		label string
		n     int
	}{{"Woke:", result.Woke}, {"Reconciled:", result.Reconciled}, {"Interrupted:", result.Interrupted}} {
		if also.n > 0 {
			count(also.label, also.n)
		}
	}
	count("Spawned:", len(result.Started))
	tag := ""
	if dry {
		tag = " (dry)"
	}
	for _, started := range result.Started {
		lines = append(lines, fmt.Sprintf("  - %s  ->  %s  @ %s%s", started.Task, started.Assignee, cmp.Or(started.Workspace, "-"), tag))
	}
	if len(result.Defaulted) > 0 {
		lines = append(lines, fmt.Sprintf("Auto-assigned to %s (setting Fallback profile): %s", v.fallback(),
			strings.Join(result.Defaulted, ", ")))
	}
	if len(result.Unassigned) > 0 {
		lines = append(lines, "Skipped (unassigned): "+strings.Join(result.Unassigned, ", "))
	}
	for _, capped := range result.Capped {
		lines = append(lines, fmt.Sprintf("Deferred (%s at per-profile cap, %d running): %s", capped.Assignee, capped.Running, capped.Task))
	}
	if len(result.Nonspawnable) > 0 {
		lines = append(lines, "Skipped (non-spawnable assignee, terminal lane, OK): "+strings.Join(result.Nonspawnable, ", "))
	}
	for _, guarded := range result.Guarded {
		lines = append(lines, fmt.Sprintf("Guarded (%s): %s", guarded.Reason, guarded.Task))
	}
	if ended := result.Ended[board.OutcomeRateLimited]; len(ended) > 0 {
		lines = append(lines, "Rate-limited (released to ready, no failure counted): "+strings.Join(ended, ", "))
	}
	if result.Waited {
		lines = append(lines, "Skipped: another icebath server is dispatching this board")
	}
	if result.Pressure != "" {
		lines = append(lines, fmt.Sprintf("Memory pressure %s: new workers restricted this tick", result.Pressure))
	}
	if stuck != "" {
		lines = append(lines, "", "⚠ "+stuck)
	}
	return strings.Join(lines, "\n")
}

// dispatch runs an immediate dispatch pass (or dry run) on the board and reports counts and wait reasons.
func (v *Verbs) dispatch(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	most, given, err := c.number("max")
	switch {
	case err != nil:
		return "", err
	case given && most < 1:
		return "", c.Wrong("--max requires a positive task count.")
	}
	limit, limited, err := c.number("failure-limit")
	switch {
	case err != nil:
		return "", err
	case limited && limit < 1:
		return "", c.Wrong("--failure-limit requires a positive attempt count, where 1 blocks a task on its first failure.")
	}
	dry := c.Has("dry-run")
	result, stuck, err := v.dispatched(c.ctx, c.slug, dry, most, limit)
	if err != nil {
		return "", c.usage(err)
	}
	if !c.Has("json") {
		return v.dispatchText(result, stuck, dry), nil
	}
	started := make([]object, len(result.Started))
	for i, task := range result.Started {
		started[i] = object{{"task_id", task.Task}, {"assignee", task.Assignee}, {"workspace", task.Workspace}}
	}
	capped := make([]object, len(result.Capped))
	for i, task := range result.Capped {
		capped[i] = object{{"task_id", task.Task}, {"assignee", task.Assignee}, {"current", task.Running}}
	}
	guarded := make([]object, len(result.Guarded))
	for i, task := range result.Guarded {
		guarded[i] = object{{"task_id", task.Task}, {"reason", task.Reason}}
	}
	return jsonText(object{{"reclaimed", result.Reclaimed}, {"crashed", strs.List(result.Ended[board.OutcomeCrashed])},
		{"timed_out", strs.List(result.Ended[board.OutcomeTimedOut])}, {"stale", strs.List(result.Ended[board.OutcomeStale])},
		{"auto_blocked", strs.List(result.Ended[board.OutcomeGaveUp])}, {"promoted", result.Promoted}, {"spawned", started},
		{"skipped_unassigned", strs.List(result.Unassigned)}, {"skipped_nonspawnable", strs.List(result.Nonspawnable)},
		{"skipped_per_profile_capped", capped}, {"auto_assigned_default", strs.List(result.Defaulted)}, {"respawn_guarded", guarded},
		{"rate_limited", strs.List(result.Ended[board.OutcomeRateLimited])}, {"skipped_locked", result.Waited},
		{"memory_pressure", strs.Nullable(result.Pressure)}, {"woke", result.Woke}, {"reconciled", result.Reconciled},
		{"interrupted", result.Interrupted}, {"stuck", strs.Nullable(stuck)}})
}

// collected removes the workspaces of archived tasks, events of finished tasks older than events days, and logs older than logs days,
// where 0 keeps them all.
func collected(ctx context.Context, store *board.Store, events, logs int) (board.Swept, error) {
	if events < 0 || logs < 0 {
		return board.Swept{}, misuse("Retention days must be 0 (keep everything) or more.")
	}
	return store.GC(ctx, time.Duration(events)*24*time.Hour, time.Duration(logs)*24*time.Hour)
}

// gcText describes a cleanup.
func gcText(swept board.Swept) string {
	return fmt.Sprintf("GC complete: %d workspace(s), %d event row(s), %d log file(s) removed", swept.Workspaces, swept.Events, swept.Logs)
}

// gc removes workspaces of archived tasks, plus events and logs older than the specified retention days (default 30, 0 disables).
func (v *Verbs) gc(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	days := map[string]int{"events": keptDays, "logs": keptDays}
	for _, name := range []string{"events", "logs"} {
		n, given, err := c.number(name)
		switch {
		case err != nil:
			return "", err
		case given:
			days[name] = n
		}
	}
	swept, err := collected(c.ctx, c.store, days["events"], days["logs"])
	if err != nil {
		return "", c.usage(err)
	}
	return gcText(swept), nil
}

// repairText describes a check or repair of a board database and reports whether the database is usable.
func repairText(report board.Repair) (string, bool) {
	switch report.Status {
	case "missing":
		return fmt.Sprintf("No kanban DB at %s, nothing to repair.", report.File), true
	case "ok":
		return fmt.Sprintf("%s: integrity_check ok, no repair needed.", report.File), true
	case "repaired":
		lines := []string{report.File + ": repaired.", "  reindexed: " + strings.Join(report.Reindexed, ", ")}
		if report.Backup != "" {
			lines = append(lines, "  pre-repair backup: "+report.Backup)
		}
		return strings.Join(append(lines, "  integrity_check now ok."), "\n"), true
	}
	lines := []string{report.File + ": CORRUPT."}
	for _, message := range report.Messages {
		lines = append(lines, "  "+message)
	}
	if len(report.Reindexed) > 0 {
		lines = append(lines, "  REINDEX ("+strings.Join(report.Reindexed, ", ")+") attempted but integrity_check is still failing:")
		for _, message := range report.After {
			lines = append(lines, "    "+message)
		}
	} else {
		lines = append(lines, "  Not an index-only failure, so automatic REINDEX repair does not apply (fail-closed).")
	}
	if report.Backup != "" {
		lines = append(lines, "  corrupt copy quarantined at: "+report.Backup)
	}
	lines = append(lines, "  Recover manually: copy kanban.db aside first, then run `sqlite3 <copy> \".recover\"` into a fresh file, never "+
		"against the live path (a sqlite3 program open to the WAL-reset bug can corrupt it further), or move the file aside to start a new "+
		"board.")
	return strings.Join(lines, "\n"), false
}

// repair checks the board database and reindexes index-only corruption after creating a backup.
func (v *Verbs) repair(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	report, err := v.boards.Repair(c.ctx, c.slug)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		text, err := jsonText(object{{"status", report.Status}, {"db_path", report.File}, {"messages", strs.List(report.Messages)},
			{"post_repair_messages", strs.List(report.After)}, {"backup_path", strs.Nullable(report.Backup)},
			{"reindexed", strs.List(report.Reindexed)}})
		switch {
		case err != nil:
			return "", err
		case report.Status == "ok" || report.Status == "repaired" || report.Status == "missing":
			return text, nil
		}
		return "", errors.New(text)
	}
	text, ok := repairText(report)
	if !ok {
		return "", errors.New(text)
	}
	return text, nil
}
