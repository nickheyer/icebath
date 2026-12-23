package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// Toolset identifier and settings group heading for kanban tools.
const (
	toolset = "kanban"
	group   = "Task board"
)

// Default and maximum row counts returned by kanban_list.
const (
	listRows = 50
	maxRows  = 200
)

// Error message returned when a non-worker caller omits task_id.
const noTask = "task_id is required: this session has no default task. Pass an explicit task_id. kanban_list shows the " +
	"ids."

// registrant exposes kanban board tools to dispatched workers and planner profiles.
type registrant struct {
	boards     *board.Boards
	host       *runner.Runner
	dispatcher *dispatch.Dispatcher
	plans      *triage.Triage
}

func Register(registry *tools.Registry, boards *board.Boards, host *runner.Runner, dispatcher *dispatch.Dispatcher, plans *triage.Triage) {
	registry.Register(registrant{boards: boards, host: host, dispatcher: dispatcher, plans: plans})
}

// worker reports whether the caller is a top-level board-dispatched worker session (not a subagent).
func worker(env *tools.Env) bool { return env.Platform == board.Source && env.Delegated == nil }

// planner reports whether the caller is a top-level session with planner tools enabled.
func planner(env *tools.Env) bool {
	return env.Delegated == nil && env.Config != nil && env.Config.GetBool(kanbanconfig.Tools)
}

// lacks explains why board tools are unavailable to a caller that is neither a worker nor a planner.
func lacks(*tools.Env) string {
	return "Requires a task board worker session or a profile with Planner tools enabled under Task board in /settings."
}

// planners explains why planner-only tools are unavailable to workers or non-planner profiles.
func planners(*tools.Env) string {
	return "Requires a profile with Planner tools enabled under Task board in /settings, and is unavailable to board workers."
}

// spec defines one kanban tool entry and its execution handler.
type spec struct {
	name, title, about, icon, subject string
	schema                            map[string]any
	// Restrict to planner profiles (excluded from board workers).
	planning bool
	// Safe to run concurrently and cancel or retry without mutating board state.
	reads bool
	// Optional per-call timeout override. A negative one disables the runner tool timeout for self-timed operations.
	limit time.Duration
	run   func(ctx context.Context, c *call) (string, error)
}

func (r registrant) Tools() []tools.Def {
	specs := []spec{
		{name: "kanban_show", title: "Show task", about: "Read a full board task", icon: tools.IconRead, subject: "task_id",
			schema: showSchema(), reads: true, run: r.show},
		{name: "kanban_list", title: "List tasks", about: "List board tasks", icon: tools.IconFind, subject: "status",
			schema: listSchema(), planning: true, reads: true, run: r.list},
		{name: "kanban_complete", title: "Complete task", about: "Mark the task done with a handoff", icon: tools.IconRecord,
			subject: "summary", schema: completeSchema(), run: r.complete},
		{name: "kanban_block", title: "Block task", about: "Stop work on the task and explain why", icon: tools.IconAsk, subject: "reason",
			schema: blockSchema(), run: r.block},
		{name: "kanban_schedule", title: "Schedule task", about: "Defer the task until a time or unblock", icon: tools.IconPlan,
			subject: "reason", schema: scheduleSchema(), run: r.schedule},
		{name: "kanban_request_review", title: "Ask for review", about: "Submit the task for review", icon: tools.IconAsk,
			subject: "summary", schema: reviewSchema(), run: r.review},
		{name: "kanban_request_changes", title: "Ask for changes", about: "Return a reviewed task for changes",
			icon: tools.IconEdit, subject: "reason", schema: changesSchema(), run: r.changes},
		{name: "kanban_heartbeat", title: "Heartbeat", about: "Report worker progress on the task", icon: tools.IconRecord, subject: "note",
			schema: heartbeatSchema(), run: r.heartbeat},
		{name: "kanban_comment", title: "Comment", about: "Add a comment to a task", icon: tools.IconWrite, subject: "task_id",
			schema: commentSchema(), run: r.comment},
		{name: "kanban_attach", title: "Attach file", about: "Attach a file to the task", icon: tools.IconWrite, subject: "filename",
			schema: attachSchema(), run: r.attach},
		{name: "kanban_attach_url", title: "Attach link", about: "Attach a file from a URL to the task", icon: tools.IconFetch,
			subject: "url", schema: attachURLSchema(), limit: -1, run: r.attachURL},
		{name: "kanban_attachments", title: "Attachments", about: "List files attached to a task", icon: tools.IconRead,
			subject: "task_id", schema: attachmentsSchema(), reads: true, run: r.attachments},
		{name: "kanban_create", title: "Add task", about: "Create a new task on the board", icon: tools.IconPlan, subject: "title",
			schema: createSchema(), run: r.create},
		{name: "kanban_unblock", title: "Unblock task", about: "Unblock a blocked or scheduled task", icon: tools.IconPlan, subject: "task_id",
			schema: unblockSchema(), planning: true, run: r.unblock},
		{name: "kanban_link", title: "Link tasks", about: "Add a parent-child task dependency", icon: tools.IconPlan, subject: "child_id",
			schema: linkSchema(), run: r.link},
		{name: "kanban_blackboard", title: "Read blackboard", about: "Read the shared blackboard of a swarm", icon: tools.IconRead,
			subject: "root_id", schema: blackboardSchema(), reads: true, run: r.blackboard},
		{name: "kanban_post", title: "Post to blackboard", about: "Share a fact on the blackboard of a swarm", icon: tools.IconWrite,
			subject: "key", schema: postSchema(), run: r.post},
	}
	defs := make([]tools.Def, len(specs))
	for i, s := range specs {
		check, missing := func(env *tools.Env) bool { return worker(env) || planner(env) }, lacks
		if s.planning {
			check, missing = func(env *tools.Env) bool { return planner(env) && !worker(env) }, planners
		}
		effect := tools.Mutates
		if s.reads {
			effect = tools.ReadOnly
		}
		var accepts []string
		if s.name == "kanban_attach_url" {
			// The handler takes title as the file name when filename is omitted.
			accepts = []string{"title"}
		}
		defs[i] = tools.Def{Name: s.name, Toolset: toolset, Title: s.title, About: s.about, Group: group, Icon: s.icon, Subject: s.subject,
			Schema: s.schema, Returns: boardReturns(), Handler: r.handle(s.name, s.schema, s.run), Check: check, Lacks: missing, Effect: effect,
			Parallel: s.reads,
			Timeout:  s.limit, Search: tools.Listed,
			// Each handler answers a missing required argument in its own words.
			Guides: requiredOf(s.schema), Accepts: accepts}
	}
	return defs
}

// requiredOf returns the argument names schema marks required.
func requiredOf(schema map[string]any) []string {
	parameters, _ := schema["parameters"].(map[string]any)
	names, _ := parameters["required"].([]string)
	return names
}

// Groups registers the Task board tool group and its config sections.
func (registrant) Groups() []tools.Group {
	return []tools.Group{{Title: group, Sections: []string{kanbanconfig.Key}, Order: 70}}
}

// call wraps a tool invocation with resolved actor, worker attempt, and ownership state.
type call struct {
	*tools.Call
	tool string
	// Caller profile recorded as the actor on board mutations.
	actor string
	// Active attempt metadata for board workers, or zero for other callers.
	attempt board.Attempt
	worker  bool
	// True for a board-platform session missing both an attempt context and planner tools, preventing unowned run handoffs.
	unbound bool
}

// handle validates tool arguments against the schema, recovers panics, and invokes the tool handler.
func (r registrant) handle(name string, schema map[string]any, run func(ctx context.Context, c *call) (string, error)) tools.Handler {
	parameters, _ := schema["parameters"].(map[string]any)
	properties, _ := parameters["properties"].(map[string]any)
	valid := slices.Sorted(maps.Keys(properties))
	return func(ctx context.Context, made *tools.Call) (result string) {
		defer func() {
			if p := recover(); p != nil {
				log.Error().Str("tool", name).Str("panic", fmt.Sprint(p)).Str("stack", string(debug.Stack())).
					Msg("Task board tool panicked")
				result = tools.ErrorResult(fmt.Errorf("%s: %v", name, p))
			}
		}()
		var unknown []string
		for key := range made.Args {
			// kanban_attach_url takes title as the file name when filename is omitted, so title is not an unknown parameter there.
			if _, ok := properties[key]; !ok && !(name == "kanban_attach_url" && key == "title") {
				unknown = append(unknown, key)
			}
		}
		if len(unknown) > 0 {
			slices.Sort(unknown)
			return tools.ErrorResult(fmt.Errorf("%s: unknown parameter(s): %s. Valid parameters: %s. Nothing changed.", name,
				strings.Join(unknown, ", "), strings.Join(valid, ", ")))
		}
		c := &call{Call: made, tool: name, actor: cmp.Or(made.Env.Config.Profile(), "worker")}
		attempt, bound := board.AttemptOf(ctx)
		switch {
		case worker(made.Env) && bound:
			c.attempt, c.worker = attempt, true
		case worker(made.Env) && !planner(made.Env):
			c.unbound = true
		}
		out, err := run(ctx, c)
		if err != nil {
			return failed(name, err)
		}
		return out
	}
}

// agentForChat explains why tasks created via tool calls for chat users do not get unattended writable folders.
const agentForChat = "This task was created on behalf of a chat user. Configure its writable folders directly in icebath to allow " +
	"unattended file edits."

// guard returns agentForChat for chat-initiated tool calls so they cannot grant unattended writable folders, or "" locally.
func (c *call) guard() string {
	if c.Env.Author == (tools.Author{}) {
		return ""
	}
	return agentForChat
}

// refused is a domain refusal error returned to the model without prefixing the tool name.
type refused string

func (r refused) Error() string { return string(r) }

// failed formats a tool error for the model and logs unexpected non-refusal errors.
func failed(name string, err error) string {
	if _, plain := errors.AsType[refused](err); plain {
		return tools.ErrorResult(err)
	}
	if _, ok := errors.AsType[*board.Refusal](err); !ok && !errors.Is(err, board.ErrNoTask) && !errors.Is(err, board.ErrNoBoard) {
		log.Debug().Str("tool", name).Err(err).Msg("Task board tool failed")
	}
	return tools.ErrorResult(errors.New(name + ": " + err.Error()))
}

// wrapped formats board.Refusal and ErrNoTask errors into a refused message using the given printf pattern.
func wrapped(err error, words, id string) error {
	if refusal, ok := errors.AsType[*board.Refusal](err); ok {
		return refused(fmt.Sprintf(words, id, refusal.Message))
	}
	if errors.Is(err, board.ErrNoTask) {
		return refused(fmt.Sprintf(words, id, "task not found"))
	}
	return err
}

// absent converts board.ErrNoTask into a standardized refused error.
func absent(err error, id string) error {
	if errors.Is(err, board.ErrNoTask) {
		return refused("task " + id + " not found")
	}
	return err
}

// store opens the target board store, enforcing that board workers only access their assigned board.
func (r registrant) store(c *call) (*board.Store, error) {
	named := c.text("board")
	if c.worker {
		if slug, err := board.Slug(named); named != "" && (err != nil || slug != c.attempt.Board) {
			return nil, refused(fmt.Sprintf("This worker is scoped to board %s and cannot access board %s.", c.attempt.Board, named))
		}
		return r.boards.Open(c.attempt.Board)
	}
	if named == "" {
		return r.boards.Open("")
	}
	slug, err := board.Slug(named)
	if err != nil {
		return nil, err
	}
	return r.boards.Open(slug)
}

// target returns the explicit task_id argument, or the worker's assigned task ID if omitted.
func (c *call) target() (string, bool) {
	if id := c.text("task_id"); id != "" {
		return id, true
	}
	return c.attempt.Task, c.worker
}

// task returns the target task ID, or a refused error with missing if none is available.
func (c *call) task(missing string) (string, error) {
	if id, ok := c.target(); ok {
		return id, nil
	}
	return "", refused(missing)
}

// own refuses attempts by a board worker to mutate a task other than its assigned task.
func (c *call) own(id string) error {
	if c.worker && id != c.attempt.Task {
		return refused(fmt.Sprintf("This worker is assigned to task %s and cannot modify %s. Use kanban_comment to comment on another task, "+
			"or kanban_create to add follow-up work.", c.attempt.Task, id))
	}
	return nil
}

// run returns the active run ID for a handoff, rejecting unbound board sessions that cannot prove run ownership.
func (c *call) run() (int64, error) {
	if c.unbound {
		return 0, refused(c.tool + " refused: this worker cannot resolve its run id, so it cannot prove that it owns the card's current " +
			"run. A stale or unbound worker must not terminate a run owned by a live successor. Re-run through the dispatcher so the run id is " +
			"pinned, or use /kanban or a profile with Planner tools on, which change a task only while no live worker owns it.")
	}
	return c.attempt.Run, nil
}

// orchestrating returns a refusal when a worker calls a planner-only tool.
func orchestrating(tool string) error {
	return refused(tool + " is orchestrator-only. Dispatcher-spawned workers must use kanban_complete, kanban_request_review, " +
		"kanban_request_changes, kanban_block, kanban_heartbeat, or kanban_comment for their assigned task.")
}

// textOf converts a JSON argument scalar or value to string, returning empty for nil.
func textOf(value any) string {
	switch value := value.(type) {
	case nil:
		return ""
	case string:
		return value
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(value, 10)
	case bool:
		return strconv.FormatBool(value)
	}
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// kind describes a JSON argument's type for validation error messages.
func kind(value any) string {
	switch value.(type) {
	case nil:
		return "nothing"
	case string:
		return "a string"
	case bool:
		return "true or false"
	case float64, int64:
		return "a number"
	case []any:
		return "a list"
	case map[string]any:
		return "an object"
	}
	return fmt.Sprintf("%T", value)
}

// text returns a trimmed string argument, or empty if omitted.
func (c *call) text(name string) string {
	return strings.TrimSpace(textOf(c.Args[name]))
}

// kept returns a trimmed string argument with embedded secrets and environment credential values redacted.
func (c *call) kept(name string) string {
	return redact.Text("", c.text(name), redact.Mode{Force: true, Read: true, Secret: true})
}

// flagWord reads a lowercase word written for a boolean tool argument and reports whether word spells a boolean.
func flagWord(word string) (value, ok bool) {
	switch word {
	case "true", "1", "yes":
		return true, true
	case "false", "0", "no":
		return false, true
	}
	return false, false
}

// flag parses a boolean argument, accepting booleans, 0/1, or string literals read by flagWord.
func (c *call) flag(name string) (bool, error) {
	switch value := c.Args[name].(type) {
	case nil:
		return false, nil
	case bool:
		return value, nil
	case float64:
		if value == 0 || value == 1 {
			return value == 1, nil
		}
	case int64:
		if value == 0 || value == 1 {
			return value == 1, nil
		}
	case string:
		if parsed, ok := flagWord(strings.ToLower(strings.TrimSpace(value))); ok {
			return parsed, nil
		}
	}
	return false, refused(name + ` must be a boolean or "true"/"false"`)
}

// whole parses an integer argument and reports whether it was provided.
func (c *call) whole(name string) (int, bool, error) {
	switch value := c.Args[name].(type) {
	case nil:
		return 0, false, nil
	case float64:
		if value == math.Trunc(value) && math.Abs(value) <= 1<<53 {
			return int(value), true, nil
		}
	case int64:
		return int(value), true, nil
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
			return n, true, nil
		}
	}
	return 0, false, refused(name + " must be an integer")
}

// list parses a string-array argument, trimming items and dropping blanks.
func (c *call) list(name, what string) ([]string, bool, error) {
	value := c.Args[name]
	if value == nil {
		return nil, false, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, false, refused(fmt.Sprintf("%s must be a list of %s, got %s", name, what, kind(value)))
	}
	out := []string{}
	for _, item := range items {
		if text := strings.TrimSpace(textOf(item)); text != "" {
			out = append(out, text)
		}
	}
	return out, true, nil
}

// metadata parses the metadata object argument and redacts embedded credentials.
func (c *call) metadata() (map[string]any, error) {
	value := c.Args["metadata"]
	if value == nil {
		return nil, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, refused("metadata must be a mapping, got " + kind(value))
	}
	if masked, ok := redact.Structured("", object).(map[string]any); ok && masked != nil {
		return masked, nil
	}
	return map[string]any{}, nil
}

// folded merges declared artifact paths into metadata["artifacts"], deduplicating entries.
func folded(metadata map[string]any, artifacts []string) map[string]any {
	out := maps.Clone(metadata)
	if out == nil {
		out = map[string]any{}
	}
	var merged []string
	switch prior := out["artifacts"].(type) {
	case []any:
		for _, item := range prior {
			if text := strings.TrimSpace(textOf(item)); text != "" && !slices.Contains(merged, text) {
				merged = append(merged, text)
			}
		}
	case string:
		if text := strings.TrimSpace(prior); text != "" {
			merged = append(merged, text)
		}
	}
	for _, path := range artifacts {
		if !slices.Contains(merged, path) {
			merged = append(merged, path)
		}
	}
	out["artifacts"] = merged
	return out
}

// ordered marshals tool result fields as a JSON object preserving insertion order.
type ordered []field

type field struct {
	key   string
	value any
}

func (o ordered) MarshalJSON() ([]byte, error) {
	var out bytes.Buffer
	out.WriteByte('{')
	for i, f := range o {
		if i > 0 {
			out.WriteByte(',')
		}
		key, err := raw(f.key)
		if err != nil {
			return nil, err
		}
		value, err := raw(f.value)
		if err != nil {
			return nil, err
		}
		out.Write(key)
		out.WriteByte(':')
		out.Write(value)
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

// raw encodes value as compact JSON without HTML escaping.
func raw(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

// succeeded encodes a JSON tool response with ok=true followed by fields.
func succeeded(fields ...field) string {
	return tools.JSON(append(ordered{{"ok", true}}, fields...))
}

// moved encodes a JSON transition response with task_id, run_id, status, and extra fields.
func moved(ctx context.Context, store *board.Store, landed board.Landed, more ...field) string {
	return succeeded(append([]field{{"task_id", landed.Task}, {"run_id", number(newest(ctx, store, landed))},
		{"status", landed.Status}}, more...)...)
}

// newest returns landed.Run if non-zero, otherwise the ID of the task's latest run (or 0 if none).
func newest(ctx context.Context, store *board.Store, landed board.Landed) int64 {
	if landed.Run != 0 {
		return landed.Run
	}
	runs, err := store.Runs(ctx, landed.Task)
	if err != nil || len(runs) == 0 {
		return 0
	}
	return runs[len(runs)-1].ID
}

// stamp returns Unix seconds for at, or nil when zero.
func stamp(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return at.Unix()
}

// number returns id, or nil when zero.
func number(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// boardReturns is the shape the kanban tools' results share, as the ordered objects of this package write them: the tasks listed, a task
// with everything that goes with it, or what an action did, after ok.
func boardReturns() map[string]any {
	words := func(description string) map[string]any { return tools.Property("string", description) }
	maybe := func(description string) map[string]any {
		return map[string]any{"type": []any{"string", "null"}, "description": description}
	}
	count := func(description string) map[string]any { return tools.Property("integer", description) }
	moment := func(description string) map[string]any {
		return map[string]any{"type": []any{"integer", "null"}, "description": description + ", in seconds since 1970."}
	}
	flag := func(description string) map[string]any { return tools.Property("boolean", description) }
	names := func(description string) map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": description}
	}
	row := tools.Returned("", []string{"id", "title", "status"}, map[string]any{
		"id":                  words("ID of the task."),
		"title":               words("Title of the task."),
		"body":                maybe("What the task asks for."),
		"assignee":            maybe("Profile the task is assigned to."),
		"status":              words("Status of the task."),
		"tenant":              maybe("Tenant the task belongs to."),
		"priority":            count("Priority of the task."),
		"workspace_kind":      words("Kind of folder the task works in."),
		"workspace_path":      maybe("Folder the task works in."),
		"branch":              maybe("Branch of the task's folder."),
		"project_id":          maybe("Project of the task."),
		"created_by":          maybe("Who made the task."),
		"created_at":          moment("When it was made"),
		"started_at":          moment("When it started"),
		"completed_at":        moment("When it was done"),
		"result":              maybe("What the task came to."),
		"current_run_id":      map[string]any{"type": []any{"integer", "null"}, "description": "Run working on the task."},
		"model_override":      maybe("Model the task runs on."),
		"provider_override":   maybe("Service of that model."),
		"reasoning_effort":    maybe("Reasoning effort of its runs."),
		"skills":              names("Skills its runs load."),
		"goal_mode":           flag("True when a judge decides whether the goal is met."),
		"completion_contract": maybe("What finishing the task takes."),
		"block_kind":          maybe("Kind of block the task is in."),
		"last_failure_error":  maybe("Why its last run failed."),
		"parents":             names("Tasks it waits on."),
		"children":            names("Tasks that wait on it."),
		"parent_count":        count("Number of tasks it waits on."),
		"child_count":         count("Number of tasks that wait on it."),
	})
	attachment := tools.Returned("", []string{"id", "filename", "size", "stored_path"}, map[string]any{
		"id":           count("ID KanbanService.Download takes."),
		"filename":     words("Name of the file."),
		"content_type": maybe("MIME type of the file."),
		"size":         count("Size of the file in bytes."),
		"uploaded_by":  maybe("Who attached it."),
		"stored_path":  words("Where the board keeps the file on the server's computer."),
		"created_at":   count("When it was attached, in seconds since 1970."),
	})
	open := func(description string, properties map[string]any) map[string]any {
		return map[string]any{"type": "array", "description": description, "items": tools.Returned("", nil, properties)}
	}
	return tools.Returned("", nil, map[string]any{
		"ok":                  flag("True when the action was done."),
		"error":               words("Why the action was not done."),
		"tasks":               map[string]any{"type": "array", "items": row, "description": "Tasks listed, for kanban_list."},
		"count":               count("Number of tasks listed."),
		"limit":               count("Most tasks listed."),
		"truncated":           flag("True when more tasks exist than were listed."),
		"next_limit":          map[string]any{"type": []any{"integer", "null"}, "description": "Limit that lists more."},
		"promoted":            count("Tasks made ready because their parents are done."),
		"profiles":            names("Profiles that have boards."),
		"task":                row,
		"current_task":        map[string]any{"type": "null", "description": "No task, when the session has none to show."},
		"hint":                words("What to do next."),
		"unsatisfied_parents": open("Parents not done yet.", map[string]any{"id": words("ID of the task."), "status": words("Its status.")}),
		"comments": open("Comments on the task.", map[string]any{"author": words("Who wrote it."), "body": words("The comment."),
			"created_at": count("When it was written, in seconds since 1970.")}),
		"events": open("What happened to the task.", map[string]any{"kind": words("Kind of event."), "payload": map[string]any{
			"description": "Details of the event."}, "created_at": count("When it happened, in seconds since 1970."),
			"run_id": map[string]any{"type": []any{"integer", "null"}, "description": "Run it happened in."}}),
		"runs": open("Runs of the task.", map[string]any{"id": count("ID of the run."), "profile": maybe("Profile it ran in."),
			"lane": words("Lane it ran in."), "status": words("Its status."), "outcome": maybe("How it ended."),
			"summary": maybe("What it did."), "error": maybe("Why it failed."), "metadata": map[string]any{"description": "Its metadata."},
			"started_at": moment("When it started"), "ended_at": moment("When it ended")}),
		"worker_context": words("What a worker on the task is told."),
		"live":           flag("True while a worker runs the task."),
		"warnings": open("Problems found with the task.", map[string]any{"kind": words("Kind of problem."), "severity": words("How serious it is."),
			"title": words("The problem."), "detail": words("More about it."), "actions": names("Commands that deal with it.")}),
		"task_id":        words("Task acted on."),
		"run_id":         map[string]any{"type": []any{"integer", "null"}, "description": "Latest run of the task."},
		"status":         words("Status of the task after the action."),
		"workspace_kind": words("Kind of folder the task works in."),
		"workspace_path": maybe("Folder the task works in."),
		"branch":         maybe("Branch of the task's folder."),
		"project_id":     maybe("Project of the task."),
		"gated":          flag("True when the task waits on a parent."),
		"gated_by":       words("Parent the task waits on."),
		"existing":       flag("True when a task with the same key existed, so none was made."),
		"subscribed":     flag("True when the session is told about the task's changes."),
		"waits":          words("Why the task waits for a worker."),
		"parent_id":      words("Parent of the dependency added."),
		"child_id":       words("Child of the dependency added."),
		"demoted":        flag("True when the child went back to waiting."),
		"comment_id":     count("ID of the comment added."),
		"root_id":        words("Root task of the swarm."),
		"blackboard":     map[string]any{"type": "object", "description": "Latest value of each key, and who posted it under _authors."},
		"key":            words("Key posted."),
		"attachment_id":  count("ID of the attachment added."),
		"size":           count("Size of the file attached, in bytes."),
		"attachments":    map[string]any{"type": "array", "items": attachment, "description": "Files attached to the task."},
		"block_kind":     maybe("Kind of block recorded."),
		"requested_kind": words("Kind of block asked for, when another was recorded."),
		"note":           words("Why the kind recorded differs."),
		"reason":         maybe("Why the task was scheduled."),
		"until":          map[string]any{"type": "string", "format": "date-time", "description": "When the task is due back."},
		"implementer":    maybe("Profile the task goes back to."),
	})
}
