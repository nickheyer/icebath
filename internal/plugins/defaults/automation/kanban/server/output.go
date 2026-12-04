package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Mark of each status in a list of tasks, the dash of an archived task among them
var marks = map[string]string{board.Triage: "◇", board.Todo: "◻", board.Scheduled: "⏱", board.Ready: "▶", board.Running: "●",
	board.Blocked: "⊘", board.Review: "◎", board.Done: "✓", board.Archived: "—"}

// Severities of a warning, the least urgent first
var severities = []string{board.Warning, board.Error, board.Critical}

// Outcomes --outcome takes: running for the runs that go on, then each way a run ends
var endings = []string{"running", board.OutcomeCompleted, board.OutcomeBlocked, board.OutcomeDependency, board.OutcomeReview,
	board.OutcomeChanges, board.OutcomeScheduled, board.OutcomeCrashed, board.OutcomeTimedOut, board.OutcomeStale, board.OutcomeSpawnFailed,
	board.OutcomeRateLimited, board.OutcomeGaveUp, board.OutcomeReclaimed, board.OutcomeInterrupted}

// Mark of each severity of a warning, the longer the more urgent
var alarms = map[string]string{board.Warning: "⚠", board.Error: "!!", board.Critical: "!!!"}

// Most characters an answer to /kanban typed in a session or a chat app holds, which one message of a chat app takes
const chatLength = 3800

// The answer as a session or a chat app shows it: at most chatLength characters, its start and its end kept and the cut said between them
func clipped(text string) string {
	return strs.Middle(text, chatLength*3/4, chatLength/4, func(omitted, _ int) string {
		return fmt.Sprintf("\n... (%d characters omitted. The Kanban screen in the terminal app shows the full answer)\n", omitted)
	})
}

// Time as the lines of /kanban give it, to the minute in the zone of this computer. Empty for none
func when(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.Local().Format("2006-01-02 15:04")
}

// One line of a task in a list: the mark of its status, its id, status, assignee and tenant, then its title
func entry(task board.Task) string {
	mark, ok := marks[task.Status]
	if !ok {
		mark = "?"
	}
	tenant := ""
	if task.Tenant != "" {
		tenant = " [" + task.Tenant + "]"
	}
	return fmt.Sprintf("%s %s  %-8s  %-20s%s  %s", mark, task.ID, task.Status, cmp.Or(task.Assignee, "(unassigned)"), tenant, task.Title)
}

// Ids of the tasks, in their order
func ids(tasks []board.Task) []string {
	out := make([]string, len(tasks))
	for i, task := range tasks {
		out[i] = task.ID
	}
	return out
}

// Counts as name=n pairs in the order of their names, the text given when there are none
func tally(counts map[string]int, none string) string {
	parts := make([]string, 0, len(counts))
	for _, name := range slices.Sorted(maps.Keys(counts)) {
		parts = append(parts, fmt.Sprintf("%s=%d", name, counts[name]))
	}
	if len(parts) == 0 {
		return none
	}
	return strings.Join(parts, ", ")
}

// Sum of the counts
func total(counts map[string]int) int {
	sum := 0
	for _, n := range counts {
		sum += n
	}
	return sum
}

// Size of a file as an export tells it: bytes under a kilobyte, otherwise to one decimal in the largest unit of 1024 that keeps it under
// 1024
func bytesOf(n int64) string {
	size := float64(n)
	if size < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	for _, unit := range []string{"KB", "MB", "GB"} {
		size /= 1024
		if size < 1024 {
			return fmt.Sprintf("%.1f %s", size, unit)
		}
	}
	return fmt.Sprintf("%.1f TB", size/1024)
}

// Value as JSON on one line, its characters kept as they are. Empty when it can't be written
func jsonOf(value any) string {
	text, err := plain(value)
	if err != nil {
		return ""
	}
	return string(text)
}

// Value as JSON on one line, nothing in it escaped for HTML
func plain(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

// A JSON object whose keys keep the order they are given in, so every answer of --json lists the keys of an object in the same order
type object []pair

// A key of a JSON object and its value
type pair struct {
	key   string
	value any
}

func (o object) MarshalJSON() ([]byte, error) {
	out := bytes.NewBufferString("{")
	for i, p := range o {
		if i > 0 {
			out.WriteByte(',')
		}
		key, err := plain(p.key)
		if err != nil {
			return nil, err
		}
		value, err := plain(p.value)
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

// What a verb answers with --json: the value with its objects' keys in their order, two spaces of indent and nothing escaped for HTML,
// with no line break after it, as the other answers have none
func jsonText(value any) (string, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// The answer of a verb run over one task or several: the object of the one alone, otherwise the list of the objects
func oneOrMany(values []object) any {
	if len(values) == 1 {
		return values[0]
	}
	return values
}

// A time as the answers of --json give it: seconds since 1970, null for none
func seconds(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return at.Unix()
}

// A number that may be unset as the answers of --json give it: the number, null for zero, which means unset
func some[T int | int64](n T) any {
	if n == 0 {
		return nil
	}
	return n
}

// A map that may be unset as the answers of --json give it: the map, null for an empty one, which means unset
func held[T any](values map[string]T) any {
	if len(values) == 0 {
		return nil
	}
	return values
}

// Counts of the tables of a board an export or an import tells: the tasks, their links, comments, events, runs and attachments, then the
// attachment files and log files, then any other by name
func tables(counts map[string]int) object {
	order := []string{"tasks", "task_links", "task_comments", "task_events", "task_runs", "task_attachments", "attachment_files", "log_files"}
	out := object{}
	for _, name := range order {
		if n, ok := counts[name]; ok {
			out = append(out, pair{name, n})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(counts)) {
		if !slices.Contains(order, name) {
			out = append(out, pair{name, counts[name]})
		}
	}
	return out
}

// A task as the answers of --json give it: the fields every task has first, its text, who and when, its workspace and project, its limits
// and the model it is held to, null for each it leaves unset. Then its effort, block kind, failures, wake time and role under the names the
// rows of the screen use, its goal loop under those of the kanban tools, and whether an attempt of it runs in some icebath at this moment
// and whether in this one
func (v *Verbs) taskDict(store *board.Store, task board.Task) object {
	return object{{"id", task.ID}, {"title", task.Title}, {"body", strs.Nullable(task.Body)}, {"assignee", strs.Nullable(task.Assignee)},
		{"status", task.Status}, {"priority", task.Priority}, {"tenant", strs.Nullable(task.Tenant)},
		{"workspace_kind", task.Workspace.Kind}, {"workspace_path", strs.Nullable(task.Workspace.Path)},
		{"branch_name", strs.Nullable(task.Workspace.Branch)}, {"project_id", strs.Nullable(task.Project)},
		{"created_by", strs.Nullable(task.CreatedBy)},
		{"created_at", seconds(task.Created)}, {"started_at", seconds(task.Started)}, {"completed_at", seconds(task.Completed)},
		{"result", strs.Nullable(task.Result)}, {"skills", strs.List(task.Skills)},
		{"max_runtime_seconds", some(int64(task.MaxRuntime / time.Second))}, {"max_retries", some(task.MaxRetries)},
		{"model_override", strs.Nullable(task.Model)}, {"provider_override", strs.Nullable(task.Provider)},
		{"session_id", strs.Nullable(task.Session)}, {"completion_contract", strs.Nullable(task.Contract)},
		{"last_failure_error", strs.Nullable(task.LastFailure)}, {"effort", strs.Nullable(task.Effort)}, {"goal_mode", task.Goal},
		{"goal_max_turns", some(task.GoalTurns)}, {"block_kind", strs.Nullable(task.BlockKind)}, {"failures", task.Failures},
		{"until", seconds(task.Until)}, {"role", strs.Nullable(task.Role)},
		{"live", task.Status == board.Running && store.Alive(task.ID)}, {"here", v.dispatcher.Running(store.Slug(), task.ID)}}
}

// A run as the answers of --json give it: its number, profile and outcome. Then for show its summary, error and metadata followed by its
// times, and listed by runs its times followed by its summary, error and metadata. Then its session and its lane
func runDict(run board.Run, listed bool) object {
	if listed {
		return object{{"id", run.ID}, {"profile", strs.Nullable(run.Profile)}, {"outcome", strs.Nullable(run.Outcome)},
			{"started_at", seconds(run.Started)}, {"ended_at", seconds(run.Ended)}, {"summary", strs.Nullable(run.Summary)},
			{"error", strs.Nullable(run.Error)}, {"metadata", held(run.Metadata)}, {"session", strs.Nullable(run.Session)},
			{"lane", run.Lane}}
	}
	return object{{"id", run.ID}, {"profile", strs.Nullable(run.Profile)}, {"outcome", strs.Nullable(run.Outcome)},
		{"summary", strs.Nullable(run.Summary)}, {"error", strs.Nullable(run.Error)}, {"metadata", held(run.Metadata)},
		{"started_at", seconds(run.Started)}, {"ended_at", seconds(run.Ended)}, {"session", strs.Nullable(run.Session)},
		{"lane", run.Lane}}
}

// A warning as the answers of --json give it: kind, severity, title, detail, the actions with each one's /kanban words as the command of
// its payload, when it was first and last seen and how often, the run it is of, null for none, and its data
func diagnosisDict(diagnosis board.Diagnosis) object {
	actions := make([]object, len(diagnosis.Actions))
	for i, action := range diagnosis.Actions {
		payload := object{}
		if action.Command != "" {
			payload = object{{"command", action.Command}}
		}
		actions[i] = object{{"kind", action.Kind}, {"label", action.Label}, {"payload", payload}, {"suggested", action.Suggested}}
	}
	data := diagnosis.Data
	if data == nil {
		data = map[string]any{}
	}
	return object{{"kind", diagnosis.Kind}, {"severity", diagnosis.Severity}, {"title", diagnosis.Title}, {"detail", diagnosis.Detail},
		{"actions", actions}, {"first_seen_at", seconds(diagnosis.First)}, {"last_seen_at", seconds(diagnosis.Last)},
		{"count", diagnosis.Count}, {"run_id", some(diagnosis.Run)}, {"data", data}}
}

// A board as the answers of --json list it: what its board.json holds, the repository of its worktrees and the project it is bound to each
// null for none, its file, whether it is in use, and its tasks by status, the archived ones too, and in all
func (v *Verbs) boardDict(ctx context.Context, found board.Board, current string) object {
	counts := v.counts(ctx, found, true)
	if counts == nil {
		counts = map[string]int{}
	}
	return object{{"slug", found.Slug}, {"name", found.Name}, {"description", found.Description}, {"icon", found.Icon},
		{"color", found.Color}, {"default_workdir", strs.Nullable(found.Workdir)}, {"project_id", strs.Nullable(found.Project)},
		{"created_at", some(found.Created)},
		{"archived", found.Archived}, {"db_path", v.file(found.Slug)}, {"is_current", found.Slug == current}, {"counts", counts},
		{"total", total(counts)}}
}

// What an event carries, as JSON after a space. Empty when it carries nothing
func carried(payload map[string]any) string {
	if len(payload) == 0 {
		return ""
	}
	return " " + jsonOf(payload)
}

// First line of the text, at most n characters
func opening(text string, n int) string {
	first, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return strs.Head(strings.TrimSpace(first), n)
}

// A value of the data of a warning as its line shows it: the items of a list joined by commas, null for none
func datum(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case string:
		return v
	case []string:
		return strings.Join(v, ",")
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = datum(item)
		}
		return strings.Join(parts, ",")
	}
	return fmt.Sprint(value)
}

// Lines of the warnings under the indent: the mark, severity and title of each, its kind ahead of the title when asked, then its data and
// the actions it suggests
func warned(diagnoses []board.Diagnosis, indent string, kinds bool) []string {
	var lines []string
	for _, diagnosis := range diagnoses {
		head := diagnosis.Title
		if kinds {
			head = diagnosis.Kind + ": " + diagnosis.Title
		}
		mark, ok := alarms[diagnosis.Severity]
		if !ok {
			mark = "?"
		}
		lines = append(lines, fmt.Sprintf("%s%s [%s] %s", indent, mark, diagnosis.Severity, head))
		if len(diagnosis.Data) > 0 {
			bits := make([]string, 0, len(diagnosis.Data))
			for _, key := range slices.Sorted(maps.Keys(diagnosis.Data)) {
				bits = append(bits, key+"="+datum(diagnosis.Data[key]))
			}
			lines = append(lines, fmt.Sprintf("%s   data: %s", indent, strings.Join(bits, " | ")))
		}
		for _, action := range diagnosis.Actions {
			if action.Suggested {
				lines = append(lines, fmt.Sprintf("%s   → %s", indent, action.Label))
			}
		}
	}
	return lines
}

// How long a run took as /kanban runs gives it: seconds under a minute, minutes under an hour, otherwise hours to one decimal
func took(length time.Duration) string {
	seconds := int64(max(length, 0) / time.Second)
	switch {
	case seconds < 60:
		return fmt.Sprintf("%ds", seconds)
	case seconds < 3600:
		return fmt.Sprintf("%dm", seconds/60)
	}
	return fmt.Sprintf("%.1fh", float64(seconds)/3600)
}

// Ending of a noun counted n times: s for any number but one
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// The words joined by spaces, trimmed
func joined(words []string) string {
	return strings.TrimSpace(strings.Join(words, " "))
}

// Why a user moved a task, after the colon the lines of a move give it. Empty for none
func suffix(reason string) string {
	if reason == "" {
		return ""
	}
	return ": " + reason
}
