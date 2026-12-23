package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Helpers holds the core services behind the board's estimate and home channel verbs, and the change signals the board list follows.
// Each may be nil. A missing service turns its verb into a refusal that says what is missing.
type Helpers struct {
	Tasks       *auxiliary.Registry
	Providers   *provider.Registry
	Transports  *transport.Registry
	Credentials *credentials.Registry
	// Places lists the chats a profile's chat apps can reach, including each app's home channel.
	Places places
	// Changes carries the project changes that rename or archive the projects boards link to. Nil leaves the board list stream
	// to the board's own signals.
	Changes *hooks.Changes
}

// places is the gateway directory the home channel verbs read.
type places interface {
	Places(ctx context.Context, profile string) []gateway.Place
}

// estimatePrompt asks the helper model for a rough read of a task's size. It is not a cost.
const estimatePrompt = "You estimate how much work an autonomous coding agent will spend on a kanban task. Given the task title and " +
	"description, respond with STRICT JSON only (no prose, no code fence):\n" +
	`{"est_tokens": <integer total tokens across the whole run>, "complexity": "S"|"M"|"L", "rationale": "<one short sentence>"}` + "\n" +
	"Base the token figure on a realistic multi-turn agent run (reading files, tool calls, edits, retries), not a single reply. " +
	"S means small and localized, M means multi-file, L means broad or ambiguous. Be honest that this is a rough guess."

// clip shortens s to at most n runes, marking the cut.
func clip(s string, n int) string {
	return strs.Fit(strings.TrimSpace(s), n, "...")
}

// braced returns the span of text from its first '{' through its last '}', which holds the JSON object when a model answer wraps it in
// prose or a code fence. It returns "" when no '}' follows the first '{'.
func braced(text string) string {
	first, last := strings.IndexByte(text, '{'), strings.LastIndexByte(text, '}')
	if first < 0 || last < first {
		return ""
	}
	return text[first : last+1]
}

// estimation is a rough read of a task's size: whether the helper model gave one and why not, the task it is for, the total tokens of a
// whole run, the size (S, M or L) and one sentence of rationale.
type estimation struct {
	ok                bool
	reason, task      string
	tokens            int
	complexity, about string
}

// estimated asks the helper model for a rough token count and size of task id, or of title and body before the task exists. A failure
// of the helper model is an estimation that is not ok, with the reason.
func (v *Verbs) estimated(ctx context.Context, from From, store *board.Store, id, title, body string) (estimation, error) {
	if id != "" {
		task, err := store.Task(ctx, id)
		if errors.Is(err, board.ErrNoTask) {
			return estimation{}, v.gone(ctx, store, "no such task: "+id, id)
		}
		if err != nil {
			return estimation{}, err
		}
		title, body = task.Title, task.Body
	}
	switch {
	case strings.TrimSpace(title) == "":
		return estimation{reason: "a title is required to estimate"}, nil
	case v.helpers.Tasks == nil:
		return estimation{reason: "no helper models are available"}, nil
	}
	client := &auxiliary.Client{Tasks: v.helpers.Tasks, Config: v.boards.Settings(from.Profile), Providers: v.helpers.Providers,
		Transports: v.helpers.Transports, Credentials: v.helpers.Credentials}
	temperature := 0.0
	asked := "Title: " + clip(title, 400) + "\n\nDescription:\n" + cmp.Or(clip(body, 4000), "(none)")
	reply, err := client.Complete(ctx, auxiliary.Request{Task: kanbanconfig.EstimateTask, Temperature: &temperature, MaxTokens: 300,
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_SYSTEM, Text: estimatePrompt}, {Role: sessionsv1.Role_ROLE_USER, Text: asked}}})
	if err != nil {
		return estimation{reason: "the helper model failed: " + strs.Line(err.Error())}, nil
	}
	text := strings.TrimSpace(reply)
	if !strings.HasPrefix(text, "{") {
		text = braced(text)
	}
	var parsed struct {
		Tokens     any    `json:"est_tokens"`
		Complexity string `json:"complexity"`
		Rationale  string `json:"rationale"`
	}
	if json.Unmarshal([]byte(text), &parsed) != nil {
		return estimation{reason: "could not parse an estimate from the model"}, nil
	}
	tokens := 0
	switch held := parsed.Tokens.(type) {
	case float64:
		tokens = int(held)
	case string:
		tokens, _ = strconv.Atoi(strings.TrimSpace(held))
	}
	size := strings.ToUpper(strings.TrimSpace(parsed.Complexity))
	if !slices.Contains([]string{"S", "M", "L"}, size) {
		size = ""
	}
	return estimation{ok: true, task: id, tokens: tokens, complexity: size, about: strings.TrimSpace(parsed.Rationale)}, nil
}

// estimateText describes an estimation, or refuses one the helper model did not give.
func estimateText(read estimation) (string, error) {
	if !read.ok {
		return "", errors.New("Estimate failed: " + read.reason + ".")
	}
	line := fmt.Sprintf("Estimate: about %d tokens", read.tokens)
	if read.complexity != "" {
		line += ", size " + read.complexity
	}
	if read.about != "" {
		line += ". " + read.about
	}
	return line, nil
}

// estimate asks the helper model for a rough token count and size of a task, by ID or from --title and --body before it exists. A
// failure is reported as a result with ok false and a reason, so clients can show it inline.
func (v *Verbs) estimate(c *call) (string, error) {
	id := ""
	if len(c.Words) > 0 {
		id = c.Words[0]
	}
	read, err := v.estimated(c.ctx, c.from, c.store, id, c.Value("title"), c.Value("body"))
	if err != nil {
		return "", err
	}
	if !c.Has("json") {
		return estimateText(read)
	}
	if !read.ok {
		return jsonText(object{{"ok", false}, {"reason", read.reason}})
	}
	return jsonText(object{{"ok", true}, {"task_id", strs.Nullable(read.task)}, {"est_tokens", read.tokens},
		{"complexity", strs.Nullable(read.complexity)}, {"rationale", strs.Nullable(read.about)}})
}

// busy is a worker busy right now: the open run of a running task, the task, and whether this server's dispatcher drives it.
type busy struct {
	run  board.Run
	task board.Task
	live bool
}

// working returns the busy workers of the board, oldest run first.
func (v *Verbs) working(ctx context.Context, store *board.Store) ([]busy, error) {
	runs, err := store.Working(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]busy, len(runs))
	for i, run := range runs {
		task, _ := store.Task(ctx, run.Task)
		out[i] = busy{run: run, task: task, live: v.dispatcher.Running(store.Slug(), run.Task)}
	}
	return out, nil
}

// workers lists the workers busy right now: open runs of running tasks.
func (v *Verbs) workers(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	found, err := v.working(c.ctx, c.store)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		rows := make([]object, len(found))
		for i, worker := range found {
			run, task := worker.run, worker.task
			rows[i] = object{{"run_id", run.ID}, {"task_id", run.Task}, {"task_title", task.Title}, {"task_status", task.Status},
				{"task_assignee", strs.Nullable(task.Assignee)}, {"profile", strs.Nullable(run.Profile)}, {"session", strs.Nullable(run.Session)},
				{"started_at", seconds(run.Started)}, {"claim_lock", strs.Nullable(run.Claim)}, {"last_heartbeat_at", seconds(run.Heartbeat)},
				{"max_runtime_seconds", int64(run.MaxRuntime / time.Second)}, {"live", worker.live}}
		}
		return jsonText(object{{"workers", rows}, {"count", len(rows)}, {"checked_at", time.Now().Unix()}})
	}
	if len(found) == 0 {
		return "No workers are running.", nil
	}
	lines := []string{fmt.Sprintf("Running workers (%d):", len(found))}
	for _, worker := range found {
		run := worker.run
		lines = append(lines, fmt.Sprintf("  run %d  %s  %s  started %s ago", run.ID, run.Task, cmp.Or(run.Profile, "-"),
			strs.Span(time.Since(run.Started).Truncate(time.Second))))
	}
	return strings.Join(lines, "\n"), nil
}

// runNamed reads the run named by the first word.
func (v *Verbs) runNamed(c *call) (board.Run, error) {
	word, err := c.One("Specify the run ID.")
	if err != nil {
		return board.Run{}, err
	}
	number, err := strconv.ParseInt(word, 10, 64)
	if err != nil || number < 1 {
		return board.Run{}, c.Wrong(fmt.Sprintf("%s is not a run ID. Run IDs are positive numbers.", strs.Typed(word)))
	}
	return c.store.Run(c.ctx, number)
}

// run shows one run.
func (v *Verbs) run(c *call) (string, error) {
	found, err := v.runNamed(c)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		return jsonText(object{{"run", runDict(found, true)}})
	}
	state := "running"
	if !found.Ended.IsZero() {
		state = cmp.Or(found.Outcome, "ended")
	}
	return fmt.Sprintf("Run %d of %s by %s: %s, started %s.", found.ID, found.Task, cmp.Or(found.Profile, "-"), state,
		found.Started.Format(time.RFC3339)), nil
}

// inspection reports whether a run's worker is alive, and why not when it is not.
type inspection struct {
	run    board.Run
	alive  bool
	reason string
}

// inspected reports whether the worker of run is alive. Workers run in this process as agent sessions, so the report covers the worker
// session: whether the dispatcher still drives it, its heartbeat, completed turns, resumes and runtime.
func (v *Verbs) inspected(store *board.Store, run board.Run) inspection {
	switch {
	case !run.Ended.IsZero():
		return inspection{run: run, reason: "run already ended"}
	case !v.dispatcher.Running(store.Slug(), run.Task):
		return inspection{run: run, reason: "no worker is driving this run in this icebath server"}
	}
	return inspection{run: run, alive: true}
}

// inspect reports whether a run's worker is alive and what it is doing.
func (v *Verbs) inspect(c *call) (string, error) {
	found, err := v.runNamed(c)
	if err != nil {
		return "", err
	}
	read := v.inspected(c.store, found)
	if c.Has("json") {
		fields := object{{"run_id", found.ID}, {"task_id", found.Task}, {"alive", read.alive}}
		if !read.alive {
			return jsonText(append(fields, pair{"reason", read.reason}))
		}
		fields = append(fields, pair{"session", strs.Nullable(found.Session)}, pair{"profile", strs.Nullable(found.Profile)},
			pair{"turns", found.Turns}, pair{"resumes", found.Resumes}, pair{"runtime_seconds", int64(time.Since(found.Started) / time.Second)},
			pair{"max_runtime_seconds", int64(found.MaxRuntime / time.Second)}, pair{"last_heartbeat_at", seconds(found.Heartbeat)})
		if !found.Heartbeat.IsZero() {
			fields = append(fields, pair{"heartbeat_age_seconds", int64(time.Since(found.Heartbeat) / time.Second)})
		}
		return jsonText(fields)
	}
	if !read.alive {
		return fmt.Sprintf("Run %d is not alive: %s.", found.ID, read.reason), nil
	}
	return fmt.Sprintf("Run %d is alive: session %s, %d turns, %d resumes, running for %s.", found.ID, cmp.Or(found.Session, "-"), found.Turns,
		found.Resumes, strs.Span(time.Since(found.Started).Truncate(time.Second))), nil
}

// terminated stops open run by reclaiming its task with reason, with the same bookkeeping and events as reclaim.
func (v *Verbs) terminated(ctx context.Context, store *board.Store, actor string, run board.Run, reason string) (string, error) {
	if !run.Ended.IsZero() {
		return "", &declined{text: fmt.Sprintf("Run %d already ended.", run.ID),
			cause: &board.Refusal{Kind: board.RefusedState, Message: "run already ended"}}
	}
	if _, err := store.Reclaim(ctx, run.Task, reason, actor); err != nil {
		return "", &declined{text: fmt.Sprintf("Run %d cannot be terminated: task %s is no longer in a state that can be reclaimed.", run.ID,
			run.Task), cause: &board.Refusal{Kind: board.RefusedState, Message: err.Error()}}
	}
	return fmt.Sprintf("Terminated run %d of %s.", run.ID, run.Task), nil
}

// terminate stops an in-flight run by reclaiming its task, with the same bookkeeping and events as reclaim.
func (v *Verbs) terminate(c *call) (string, error) {
	found, err := v.runNamed(c)
	if err != nil {
		return "", err
	}
	said, err := v.terminated(c.ctx, c.store, c.actor(), found, c.Value("reason"))
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		return jsonText(object{{"ok", true}, {"run_id", found.ID}, {"task_id", found.Task}})
	}
	return said, nil
}

// moveTo returns the board move that takes a task from its status to the target status without a required reason, or false when the
// workflow has none.
func moveTo(from, to string) (board.Move, bool) {
	for _, move := range board.MovesFrom(from) {
		if move.To == to && !move.Needs {
			return move, true
		}
	}
	return board.Move{}, false
}

// bulking is one change applied to many tasks. A nil field changes nothing.
type bulking struct {
	ids                               []string
	status, assignee, result, summary *string
	model, provider, effort           *string
	priority                          *int
	metadata                          map[string]any
	archive, reclaim                  bool
}

// bulked is the outcome of a bulk change on one task: whether every change applied, and the first refusal when one did not.
type bulked struct {
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// bulkedOf applies change to each task on its own, through the move that reaches the status, the assignment, the edit and the model
// change, so one refusal does not stop the others.
func (v *Verbs) bulkedOf(ctx context.Context, from From, store *board.Store, change bulking) ([]bulked, error) {
	if len(change.ids) == 0 {
		return nil, misuse("Specify the tasks to change.")
	}
	status := ""
	if change.status != nil {
		status = strings.ToLower(strings.TrimSpace(*change.status))
	}
	switch {
	case status == board.Running:
		return nil, misuse("Tasks cannot be set to running directly. Run /kanban dispatch to start eligible tasks.")
	case status != "" && !slices.ContainsFunc(board.Moves, func(move board.Move) bool { return move.To == status }):
		return nil, misuse("%s is not a status a bulk change can set.", strs.Typed(status))
	}
	actor := cmp.Or(strings.TrimSpace(from.Profile), "user")
	var results []bulked
	for _, id := range change.ids {
		entry := bulked{ID: id, OK: true}
		fail := func(err error) {
			if err != nil && entry.OK {
				entry.OK, entry.Error = false, strs.Line(err.Error())
			}
		}
		task, err := store.Task(ctx, id)
		if err != nil {
			entry.OK, entry.Error = false, "not found"
			results = append(results, entry)
			continue
		}
		move, movable := moveTo(task.Status, status)
		switch {
		case change.archive:
			_, err := answer(v.archived(ctx, store, actor, id))
			fail(err)
		case status == "" || status == task.Status:
		case !movable:
			fail(fmt.Errorf("A %s task cannot move to %s.", task.Status, status))
		default:
			take := moving{}
			if change.summary != nil {
				take.reason = *change.summary
			}
			if status == board.Done {
				if change.result != nil {
					take.result = *change.result
				}
				take.metadata = change.metadata
			}
			_, _, err := v.move(ctx, from, store, task, move.Verb, take)
			fail(err)
		}
		if change.assignee != nil {
			profile := nobody(*change.assignee)
			if change.reclaim {
				_, err = v.reassigned(ctx, store, actor, id, profile, true, "")
			} else {
				_, err = v.assigned(ctx, store, actor, id, profile)
			}
			fail(err)
		}
		if change.priority != nil {
			_, err := v.edited(ctx, store, actor, id, board.Edit{Priority: change.priority})
			fail(err)
		}
		if change.model != nil || change.effort != nil {
			vendor := change.provider
			if change.model == nil {
				vendor = nil
			}
			_, err := v.modeled(ctx, store, actor, id, change.model, vendor, change.effort)
			fail(err)
		}
		results = append(results, entry)
	}
	return results, nil
}

// bulkText describes the outcomes of a bulk change.
func bulkText(results []bulked) string {
	lines := []string{fmt.Sprintf("Changed %d tasks:", len(results))}
	for _, result := range results {
		if result.OK {
			lines = append(lines, "  "+result.ID+": ok")
		} else {
			lines = append(lines, "  "+result.ID+": "+result.Error)
		}
	}
	return strings.Join(lines, "\n")
}

// bulk applies the same change to many tasks: a status move, archiving, an assignee, a priority, and model or effort overrides. Each
// task is changed on its own through the matching verb, so one refusal does not stop the others, and the result lists each outcome.
func (v *Verbs) bulk(c *call) (string, error) {
	change := bulking{ids: c.targets(c.Words), status: c.Pointer("status"), assignee: c.Pointer("assignee"), result: c.Pointer("result"),
		summary: c.Pointer("summary"), model: c.Pointer("model"), provider: c.Pointer("provider"), effort: c.Pointer("effort"),
		archive: c.Has("archive"), reclaim: c.Has("reclaim")}
	priority, given, err := c.number("priority")
	if err != nil {
		return "", err
	}
	if given {
		change.priority = &priority
	}
	if change.metadata, err = c.metadata(); err != nil {
		return "", err
	}
	results, err := v.bulkedOf(c.ctx, c.from, c.store, change)
	if err != nil {
		return "", c.usage(err)
	}
	if c.Has("json") {
		return jsonText(object{{"results", results}})
	}
	return bulkText(results), nil
}

// workflow lists the board columns in display order and the manual moves between them.
func (v *Verbs) workflow(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	if c.Has("json") {
		columns := make([]object, len(board.Columns))
		for i, column := range board.Columns {
			columns[i] = object{{"key", column.Key}, {"label", column.Label}, {"order", i}}
		}
		moves := make([]object, len(board.Moves))
		for i, move := range board.Moves {
			kinds := make([]object, len(move.Kinds))
			for j, kind := range move.Kinds {
				kinds[j] = object{{"value", kind.Value}, {"title", kind.Title}, {"about", kind.About}}
			}
			moves[i] = object{{"verb", move.Verb}, {"to", move.To}, {"from", move.From}, {"about", move.About}, {"asks", move.Asks},
				{"reason", strs.Nullable(move.Reason)}, {"reason_required", move.Needs}, {"until", move.Until}, {"kinds", kinds},
				{"reviewer", move.Reviewer}, {"result", move.Result}, {"metadata", move.Metadata}, {"dry_run", move.DryRun}}
		}
		return jsonText(object{{"columns", columns}, {"moves", moves}})
	}
	var labels []string
	for _, column := range board.Columns {
		labels = append(labels, column.Label)
	}
	lines := []string{"Columns: " + strings.Join(labels, ", "), "Moves:"}
	for _, move := range board.Moves {
		lines = append(lines, fmt.Sprintf("  %s: %s to %s", move.Verb, strings.Join(move.From, "/"), move.To))
	}
	return strings.Join(lines, "\n"), nil
}

// orchestrating is a change to how the board plans work. A nil field keeps the setting.
type orchestrating struct {
	planner, assignee  *string
	decompose, promote *bool
}

// orchestrated is how the board plans work: the planner and default assignee as set and as resolved (an unset or unknown profile
// resolves to the active profile), whether rough tasks are split and finished children promoted automatically, and the active profile.
type orchestrated struct {
	planner, assignee, resolvedPlanner, resolvedAssignee, active string
	decompose, promote                                           bool
}

// orchestratedOf applies change to the settings of profile and returns how the board plans work.
func (v *Verbs) orchestratedOf(profile string, change orchestrating) (orchestrated, error) {
	cfg := v.boards.Settings(profile)
	known := func(name string) bool { return name != "" && slices.Contains(cfg.Profiles(), name) }
	for _, field := range []struct {
		value *string
		key   string
	}{{change.planner, kanbanconfig.Planner}, {change.assignee, kanbanconfig.DefaultAssignee}} {
		if field.value == nil {
			continue
		}
		name := strings.TrimSpace(*field.value)
		if name != "" && !known(name) {
			return orchestrated{}, &lost{text: fmt.Sprintf("Profile %s does not exist.", strs.Typed(name))}
		}
		if err := cfg.Set(field.key, name); err != nil {
			return orchestrated{}, err
		}
	}
	for _, field := range []struct {
		value *bool
		key   string
	}{{change.decompose, kanbanconfig.Decompose}, {change.promote, kanbanconfig.Promote}} {
		if field.value == nil {
			continue
		}
		if err := cfg.Set(field.key, *field.value); err != nil {
			return orchestrated{}, err
		}
	}
	active := cfg.Profile()
	resolve := func(name string) string {
		if known(name) {
			return name
		}
		return active
	}
	planner, assignee := strings.TrimSpace(cfg.GetString(kanbanconfig.Planner)), strings.TrimSpace(cfg.GetString(kanbanconfig.DefaultAssignee))
	return orchestrated{planner: planner, assignee: assignee, resolvedPlanner: resolve(planner), resolvedAssignee: resolve(assignee),
		active: active, decompose: cfg.GetBool(kanbanconfig.Decompose), promote: cfg.GetBool(kanbanconfig.Promote)}, nil
}

// orchestrationText describes how the board plans work.
func orchestrationText(read orchestrated) string {
	return fmt.Sprintf("Planner: %s\nDefault assignee: %s\nSplit rough tasks automatically: %t\nPromote finished children automatically: %t",
		read.resolvedPlanner, read.resolvedAssignee, read.decompose, read.promote)
}

// orchestration shows or changes how the board plans work: the planner profile that splits tasks, the default assignee, and whether
// rough tasks are split and finished children promoted automatically. An unset or unknown profile resolves to the active profile.
func (v *Verbs) orchestration(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	change := orchestrating{planner: c.Pointer("planner"), assignee: c.Pointer("default-assignee")}
	for _, field := range []struct {
		option string
		to     **bool
	}{{"auto-decompose", &change.decompose}, {"auto-promote", &change.promote}} {
		if !c.Has(field.option) {
			continue
		}
		on, err := strconv.ParseBool(c.Value(field.option))
		if err != nil {
			return "", c.Wrong(fmt.Sprintf("--%s takes true or false.", field.option))
		}
		*field.to = &on
	}
	read, err := v.orchestratedOf(c.from.Profile, change)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		return jsonText(object{{"orchestrator_profile", read.planner}, {"default_assignee", read.assignee},
			{"auto_decompose", read.decompose}, {"auto_promote_children", read.promote}, {"resolved_orchestrator_profile", read.resolvedPlanner},
			{"resolved_default_assignee", read.resolvedAssignee}, {"active_profile", read.active}})
	}
	return orchestrationText(read), nil
}

// homes returns the home channels of the chat apps of profile, sorted by app.
func (v *Verbs) homes(ctx context.Context, profile string) []gateway.Place {
	if v.helpers.Places == nil {
		return nil
	}
	var out []gateway.Place
	for _, place := range v.helpers.Places.Places(ctx, profile) {
		if place.Home {
			out = append(out, place)
		}
	}
	slices.SortFunc(out, func(a, b gateway.Place) int { return strings.Compare(a.App, b.App) })
	return out
}

// homesOf returns the home channels of the caller's chat apps and the subscriptions of task id, which mark the channels it notifies.
func (v *Verbs) homesOf(ctx context.Context, from From, store *board.Store, id string) ([]gateway.Place, []board.Subscription, error) {
	var subs []board.Subscription
	if id != "" {
		var err error
		if subs, err = store.Subscriptions(ctx, id, nil); err != nil {
			return nil, nil, err
		}
	}
	return v.homes(ctx, from.Profile), subs, nil
}

// notifies reports whether subs deliver to the home channel place.
func notifies(subs []board.Subscription, place gateway.Place) bool {
	return slices.ContainsFunc(subs, func(sub board.Subscription) bool {
		return sub.Place == place.App && sub.Chat == place.Chat.ID && sub.Thread == place.Chat.Thread
	})
}

// homeChannels lists every chat app home channel and, for a task, whether the task notifies it.
func (v *Verbs) homeChannels(c *call) (string, error) {
	id := ""
	if len(c.Words) > 0 {
		id = c.Words[0]
	}
	homes, subs, err := v.homesOf(c.ctx, c.from, c.store, id)
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		rows := make([]object, len(homes))
		for i, home := range homes {
			rows[i] = object{{"platform", home.App}, {"chat_id", home.Chat.ID}, {"thread_id", home.Chat.Thread},
				{"name", cmp.Or(home.Chat.Title, "Home")}, {"subscribed", notifies(subs, home)}}
		}
		return jsonText(object{{"home_channels", rows}})
	}
	if len(homes) == 0 {
		return "No chat app has a home channel. Send /sethome in a chat to set one.", nil
	}
	lines := []string{"Home channels:"}
	for _, home := range homes {
		mark := ""
		if notifies(subs, home) {
			mark = "  (subscribed)"
		}
		lines = append(lines, fmt.Sprintf("  %s: %s%s", home.AppTitle, cmp.Or(home.Chat.Title, home.Target), mark))
	}
	return strings.Join(lines, "\n"), nil
}

// homeSubscribed subscribes task id to the home channel of chat app app when on is set, and removes that subscription otherwise.
func (v *Verbs) homeSubscribed(ctx context.Context, from From, store *board.Store, id, app string, on bool) (gateway.Place, string, error) {
	app = strings.ToLower(strings.TrimSpace(app))
	homes := v.homes(ctx, from.Profile)
	at := slices.IndexFunc(homes, func(place gateway.Place) bool { return place.App == app })
	if at < 0 {
		return gateway.Place{}, "", &lost{text: fmt.Sprintf("No home channel is set for %s. Send /sethome in the chat that should receive "+
			"notifications.", app)}
	}
	home := homes[at]
	target := aim{app: home.App, chat: home.Chat.ID, thread: home.Chat.Thread}
	var said string
	var err error
	if on {
		said, err = v.subscribed(ctx, from, store, id, target, "")
	} else {
		said, err = v.unsubscribed(ctx, from, store, id, target)
	}
	return home, said, err
}

// homeSubscribe subscribes or unsubscribes a task to a chat app's home channel.
func (v *Verbs) homeSubscribe(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Specify the task, then the chat app.")
	}
	id := c.Words[0]
	home, said, err := v.homeSubscribed(c.ctx, c.from, c.store, id, c.Words[1], c.verb.name == "home-subscribe")
	if err != nil {
		return "", c.usage(err)
	}
	if c.Has("json") {
		return jsonText(object{{"ok", true}, {"task_id", id}, {"home_channel", object{{"platform", home.App}, {"chat_id", home.Chat.ID},
			{"thread_id", home.Chat.Thread}, {"name", cmp.Or(home.Chat.Title, "Home")}}}})
	}
	return said, nil
}

// Upload stores uploaded file bytes as an attachment of a task on the board slug (the current board when blank).
func (v *Verbs) Upload(ctx context.Context, from From, slug, task, name, kind string, data io.Reader) (board.Attachment, error) {
	if from.Limited {
		return board.Attachment{}, errors.New("You are not allowed to change the board.")
	}
	store, err := v.storeFor(slug)
	if err != nil {
		return board.Attachment{}, err
	}
	if name, err = fileName(name); err != nil {
		return board.Attachment{}, err
	}
	return v.attached(ctx, store, task, name, kind, data, cmp.Or(strings.TrimSpace(from.Profile), "user"))
}

// Download returns an attachment on the board slug (the current board when blank) for reading, its Path set to the resolved stored file,
// which must lie inside the board's attachments folder.
func (v *Verbs) Download(ctx context.Context, slug string, id int64) (board.Attachment, error) {
	store, err := v.storeFor(slug)
	if err != nil {
		return board.Attachment{}, err
	}
	kept, err := store.Attachment(ctx, id)
	if err != nil {
		return board.Attachment{}, err
	}
	if kept.Path, err = store.Stored(kept); err != nil {
		return board.Attachment{}, &lost{text: err.Error()}
	}
	return kept, nil
}

// downloaded returns attachment id on the board slug (the current board when blank) with the bytes of its stored file.
func (v *Verbs) downloaded(ctx context.Context, slug string, id int64) (board.Attachment, []byte, error) {
	kept, err := v.Download(ctx, slug, id)
	if err != nil {
		return board.Attachment{}, nil, err
	}
	content, err := os.ReadFile(kept.Path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return board.Attachment{}, nil, &lost{text: fmt.Sprintf("Attachment %d has no stored file in the board folder.", id)}
	case err != nil:
		return board.Attachment{}, nil, err
	}
	return kept, content, nil
}

// storeFor opens the board slug, or the current board when slug is blank.
func (v *Verbs) storeFor(slug string) (*board.Store, error) {
	picked, err := v.pick(strings.TrimSpace(slug))
	if err != nil {
		return nil, err
	}
	return v.open(picked)
}
