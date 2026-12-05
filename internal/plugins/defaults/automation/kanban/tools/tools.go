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

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Toolset of the tools, which a subagent never gets, and the heading the app lists them under
const (
	toolset = "kanban"
	group   = "Task board"
)

// Most rows kanban_list gives when it is asked for none, and the most it gives
const (
	listRows = 50
	maxRows  = 200
)

// What a call is told that names no task and makes none of its own
const noTask = "task_id is required: this session has no default task. Pass an explicit task_id. kanban_list shows the " +
	"ids."

// The tools of the shared task board, for the workers it starts and the profiles that plan on it: the boards, the host whose judge rules
// on the hand-offs of goal tasks and whose sessions follow the tasks they make, the dispatcher that says why a ready task would wait, and
// the helper sessions of triage, whose models the warnings of a triage task name
type registrant struct {
	boards     *board.Boards
	host       *runner.Runner
	dispatcher *dispatch.Dispatcher
	plans      *triage.Triage
}

func Register(registry *tools.Registry, boards *board.Boards, host *runner.Runner, dispatcher *dispatch.Dispatcher, plans *triage.Triage) {
	registry.Register(registrant{boards: boards, host: host, dispatcher: dispatcher, plans: plans})
}

// A worker of the board: a session the dispatcher started, never a subagent of one
func worker(env *tools.Env) bool { return env.Platform == board.Source && env.Delegated == nil }

// A profile that opted into the planner tools, never a subagent
func planner(env *tools.Env) bool {
	return env.Delegated == nil && env.Config != nil && env.Config.GetBool(kanbanconfig.Tools)
}

// What a tool of the board lacks for a session that is neither a worker nor a planner
func lacks(*tools.Env) string {
	return "It is for task board workers, and for profiles with Planner tools on under Task board in /settings."
}

// What a tool only planners have lacks for a session that is no planner, or a worker of the board
func planners(*tools.Env) string {
	return "It is for profiles with Planner tools on under Task board in /settings, and never for the workers the board starts."
}

// One tool of the board as Tools lists it: what the model and the app see of it, and what a call of it does
type spec struct {
	name, title, about, icon, subject string
	schema                            map[string]any
	// Offered to planners alone, never to a worker
	planning bool
	// Only reads the board, so a call may be stopped or repeated and runs beside the other calls of its reply
	reads bool
	// Longest a call may take when the agent's own limit is shorter, for a tool with a budget of its own: negative for one that watches
	// its own liveness and ends itself, which the agent gives no limit. The agent's limit for none
	limit time.Duration
	run   func(ctx context.Context, c *call) (string, error)
}

func (r registrant) Tools() []tools.Def {
	specs := []spec{
		{name: "kanban_show", title: "Show task", about: "Read a full board task", icon: tools.IconRead, subject: "task_id",
			schema: showSchema(), reads: true, run: r.show},
		{name: "kanban_list", title: "List tasks", about: "List the board's tasks", icon: tools.IconFind, subject: "status",
			schema: listSchema(), planning: true, reads: true, run: r.list},
		{name: "kanban_complete", title: "Complete task", about: "Mark the task done with a handoff", icon: tools.IconRecord,
			subject: "summary", schema: completeSchema(), run: r.complete},
		{name: "kanban_block", title: "Block task", about: "Stop work on the task and say why", icon: tools.IconAsk, subject: "reason",
			schema: blockSchema(), run: r.block},
		{name: "kanban_schedule", title: "Schedule task", about: "Park the task until a time or an unblock", icon: tools.IconPlan,
			subject: "reason", schema: scheduleSchema(), run: r.schedule},
		{name: "kanban_request_review", title: "Ask for review", about: "Hand the task to a reviewer", icon: tools.IconAsk,
			subject: "summary", schema: reviewSchema(), run: r.review},
		{name: "kanban_request_changes", title: "Ask for changes", about: "Send a reviewed task back with changes to make",
			icon: tools.IconEdit, subject: "reason", schema: changesSchema(), run: r.changes},
		{name: "kanban_heartbeat", title: "Heartbeat", about: "Tell the board the work is still running", icon: tools.IconRecord, subject: "note",
			schema: heartbeatSchema(), run: r.heartbeat},
		{name: "kanban_comment", title: "Comment", about: "Add a note to a task", icon: tools.IconWrite, subject: "task_id",
			schema: commentSchema(), run: r.comment},
		{name: "kanban_attach", title: "Attach file", about: "Attach a file to the task", icon: tools.IconWrite, subject: "filename",
			schema: attachSchema(), run: r.attach},
		{name: "kanban_attach_url", title: "Attach link", about: "Attach a file from a link to the task", icon: tools.IconFetch,
			subject: "url", schema: attachURLSchema(), limit: -1, run: r.attachURL},
		{name: "kanban_attachments", title: "Attachments", about: "List the files attached to a task", icon: tools.IconRead,
			subject: "task_id", schema: attachmentsSchema(), reads: true, run: r.attachments},
		{name: "kanban_create", title: "Add task", about: "Put a new task on the board", icon: tools.IconPlan, subject: "title",
			schema: createSchema(), run: r.create},
		{name: "kanban_unblock", title: "Unblock task", about: "Send a blocked task back to work", icon: tools.IconPlan, subject: "task_id",
			schema: unblockSchema(), planning: true, run: r.unblock},
		{name: "kanban_link", title: "Link tasks", about: "Make one task wait for another", icon: tools.IconPlan, subject: "child_id",
			schema: linkSchema(), run: r.link},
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
		defs[i] = tools.Def{Name: s.name, Toolset: toolset, Title: s.title, About: s.about, Group: group, Icon: s.icon, Subject: s.subject,
			Schema: s.schema, Handler: r.handle(s.name, s.schema, s.run), Check: check, Lacks: missing, Effect: effect, Parallel: s.reads,
			Timeout: s.limit, Search: tools.Listed}
	}
	return defs
}

// The tools are listed under Task board, with the settings each profile has for its work on the board as their options
func (registrant) Groups() []tools.Group {
	return []tools.Group{{Title: group, Sections: []string{kanbanconfig.Key}, Order: 70}}
}

// One call of a tool of the board: the call as the tools host hands it, the tool, and who makes it
type call struct {
	*tools.Call
	tool string
	// Profile that makes the call, which the board records as the actor of what it changes
	actor string
	// Attempt of a worker of the board, which its turn carries. The zero attempt for any other caller
	attempt board.Attempt
	worker  bool
	// unbound marks a board session with no attempt in its turn and no planner tools in its profile, so it can't prove that it owns a run
	unbound bool
}

// Handler of the calls of the tool: arguments its schema does not name refused, then the call run for who makes it, a failure handed back
// as the model reads it, a panic of the tool's work too
func (r registrant) handle(name string, schema map[string]any, run func(ctx context.Context, c *call) (string, error)) tools.Handler {
	parameters, _ := schema["parameters"].(map[string]any)
	properties, _ := parameters["properties"].(map[string]any)
	valid := slices.Sorted(maps.Keys(properties))
	return func(ctx context.Context, made *tools.Call) (result string) {
		defer func() {
			if p := recover(); p != nil {
				log.Error().Str("tool", name).Str("panic", fmt.Sprint(p)).Str("stack", string(debug.Stack())).
					Msg("A task board tool failed")
				result = tools.ErrorResult(fmt.Errorf("%s: %v", name, p))
			}
		}()
		var unknown []string
		for key := range made.Args {
			// The title of a link names the file kanban_attach_url keeps when no filename is given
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

// Refusal a tool hands the model in words of its own, never after the tool's name
type refused string

func (r refused) Error() string { return string(r) }

// Result of a call that failed: a refusal in the tool's own words as it is, anything else after the tool's name. A failure that is no
// refusal of the board and names no board or task that is missing logged
func failed(name string, err error) string {
	if _, plain := errors.AsType[refused](err); plain {
		return tools.ErrorResult(err)
	}
	if _, ok := errors.AsType[*board.Refusal](err); !ok && !errors.Is(err, board.ErrNoTask) && !errors.Is(err, board.ErrNoBoard) {
		log.Debug().Str("tool", name).Err(err).Msg("A task board tool failed")
	}
	return tools.ErrorResult(errors.New(name + ": " + err.Error()))
}

// A refusal of the board in the words the tool gives it, the task's id and the refusal's words filled into them, a task not on the board
// said so in them too. Any other error as it is
func wrapped(err error, words, id string) error {
	if refusal, ok := errors.AsType[*board.Refusal](err); ok {
		return refused(fmt.Sprintf(words, id, refusal.Message))
	}
	if errors.Is(err, board.ErrNoTask) {
		return refused(fmt.Sprintf(words, id, "task not found"))
	}
	return err
}

// The error of a read of the task, a task not on the board said as the tools say it
func absent(err error, id string) error {
	if errors.Is(err, board.ErrNoTask) {
		return refused("task " + id + " not found")
	}
	return err
}

// Store of the board the call works on: a worker's own, which a board it names must be. Otherwise the board it names, otherwise the board
// in use
func (r registrant) store(c *call) (*board.Store, error) {
	named := c.text("board")
	if c.worker {
		if slug, err := board.Slug(named); named != "" && (err != nil || slug != c.attempt.Board) {
			return nil, refused(fmt.Sprintf("This worker works on the board %s, so it does not reach the board %s.", c.attempt.Board, named))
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

// Task the call names, otherwise a worker's own. false when there is neither
func (c *call) target() (string, bool) {
	if id := c.text("task_id"); id != "" {
		return id, true
	}
	return c.attempt.Task, c.worker
}

// Task the call names, otherwise a worker's own. The refusal given when there is neither
func (c *call) task(missing string) (string, error) {
	if id, ok := c.target(); ok {
		return id, nil
	}
	return "", refused(missing)
}

// Refusal of a worker changing a task other than its own, nil for its own task and for a caller that is no worker
func (c *call) own(id string) error {
	if c.worker && id != c.attempt.Task {
		return refused(fmt.Sprintf("This worker works on task %s, so it does not change %s. Use kanban_comment to tell another task "+
			"something, or kanban_create to add follow-up work.", c.attempt.Task, id))
	}
	return nil
}

// run returns the run that a hand-off closes: the worker's own run, or zero for a caller without a run, which changes a task only while no
// live attempt owns it. It refuses a board session that can't prove that it owns a run
func (c *call) run() (int64, error) {
	if c.unbound {
		return 0, refused(c.tool + " refused: this worker cannot resolve its run id, so it cannot prove that it owns the card's current " +
			"run. A stale or unbound worker must not terminate a run owned by a live successor. Re-run through the dispatcher so the run id is " +
			"pinned, or use /kanban or a profile with Planner tools on, which change a task only while no live worker owns it.")
	}
	return c.attempt.Run, nil
}

// Refusal of a tool of planners that a worker reached
func orchestrating(tool string) error {
	return refused(tool + " is orchestrator-only. Dispatcher-spawned workers must use kanban_complete, kanban_request_review, " +
		"kanban_request_changes, kanban_block, kanban_heartbeat, or kanban_comment for their assigned task.")
}

// Text an argument's value holds: a number as it reads, a list or an object as JSON. Nothing for null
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

// What kind of value an argument holds, as a refusal names it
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

// Text the argument holds, trimmed. Empty when it is left out
func (c *call) text(name string) string {
	return strings.TrimSpace(textOf(c.Args[name]))
}

// Text the argument holds, trimmed, with the secrets in it masked, for words the board keeps
func (c *call) kept(name string) string {
	return redact.File(c.text(name), false)
}

// Words a boolean argument may be given as
var flags = map[string]bool{"true": true, "1": true, "yes": true, "false": false, "0": false, "no": false}

// Boolean the argument holds as true or false, 0 or 1, or one of the words of flags. false when it is left out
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
		if parsed, ok := flags[strings.ToLower(strings.TrimSpace(value))]; ok {
			return parsed, nil
		}
	}
	return false, refused(name + ` must be a boolean or "true"/"false"`)
}

// Whole number the argument holds, and whether it was given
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

// Items of a list argument as text, trimmed, blank ones left out, and whether it was given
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

// Object the metadata argument holds with the secrets in its words masked through its JSON, nil when it is left out. A strict call refuses
// metadata whose masked JSON no longer reads. Any other keeps it as given, for the board masks each of its values
func (c *call) metadata(strict bool) (map[string]any, error) {
	value := c.Args["metadata"]
	if value == nil {
		return nil, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, refused("metadata must be a mapping, got " + kind(value))
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return nil, err
	}
	var masked map[string]any
	if err := json.Unmarshal([]byte(redact.File(string(encoded), false)), &masked); err != nil || masked == nil {
		if strict {
			return nil, refused("metadata could not be safely serialized")
		}
		return object, nil
	}
	return masked, nil
}

// Copy of the metadata with the artifacts a hand-off declares added to the paths it names as artifacts, each once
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

// Object of a result whose keys are written in the order given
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

// Compact JSON of the value, text left unescaped
func raw(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

// Result of a call that went through: ok, then the fields in order
func succeeded(fields ...field) string {
	return tools.JSON(append(ordered{{"ok", true}}, fields...))
}

// Result of a hand-off or a move of a task: where it left the task, the run it closed or else its newest, then the fields of the tool
func moved(ctx context.Context, store *board.Store, landed board.Landed, more ...field) string {
	return succeeded(append([]field{{"task_id", landed.Task}, {"run_id", number(newest(ctx, store, landed))},
		{"status", landed.Status}}, more...)...)
}

// Run a change closed, otherwise the newest run of the task, zero for a task that never ran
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

// Seconds of a time as a result gives it, null for none
func stamp(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return at.Unix()
}

// Id of a run as a result gives it, null for none
func number(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}
