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
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// statusMark returns the glyph marking a task status in task list rows, or "?" for a status the board does not define.
func statusMark(status string) string {
	switch status {
	case board.Triage:
		return "◇"
	case board.Todo:
		return "◻"
	case board.Scheduled:
		return "⏱"
	case board.Ready:
		return "▶"
	case board.Running:
		return "●"
	case board.Blocked:
		return "⊘"
	case board.Review:
		return "◎"
	case board.Done:
		return "✓"
	case board.Archived:
		return "—"
	}
	return "?"
}

// Diagnostic severity levels in ascending urgency order.
var severities = []string{board.Warning, board.Error, board.Critical}

// Valid outcome filter values for run listings.
var endings = []string{"running", board.OutcomeCompleted, board.OutcomeBlocked, board.OutcomeDependency, board.OutcomeReview,
	board.OutcomeChanges, board.OutcomeScheduled, board.OutcomeCrashed, board.OutcomeTimedOut, board.OutcomeStale, board.OutcomeSpawnFailed,
	board.OutcomeRateLimited, board.OutcomeGaveUp, board.OutcomeReclaimed, board.OutcomeInterrupted}

// severityMark returns the text marker for a diagnostic severity level, or "?" for a level the board does not define.
func severityMark(severity string) string {
	switch severity {
	case board.Warning:
		return "⚠"
	case board.Error:
		return "!!"
	case board.Critical:
		return "!!!"
	}
	return "?"
}

// when formats a timestamp in local time, or returns empty when at is zero.
func when(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.Local().Format("2006-01-02 15:04")
}

// entry formats one summary line for a task list.
func entry(task board.Task) string {
	mark := statusMark(task.Status)
	tenant := ""
	if task.Tenant != "" {
		tenant = " [" + task.Tenant + "]"
	}
	return fmt.Sprintf("%s %s  %-8s  %-20s%s  %s", mark, task.ID, task.Status, cmp.Or(task.Assignee, "(unassigned)"), tenant, task.Title)
}

// ids extracts task IDs in slice order.
func ids(tasks []board.Task) []string {
	out := make([]string, len(tasks))
	for i, task := range tasks {
		out[i] = task.ID
	}
	return out
}

// tally formats sorted name=count pairs, or returns none if empty.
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

// total sums all map values.
func total(counts map[string]int) int {
	sum := 0
	for _, n := range counts {
		sum += n
	}
	return sum
}

// bytesOf formats a byte count using binary IEC thresholds with decimal units.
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

// jsonOf encodes value as compact single-line JSON without HTML escaping, returning empty on error.
func jsonOf(value any) string {
	text, err := plain(value)
	if err != nil {
		return ""
	}
	return string(text)
}

// plain encodes value as compact JSON without HTML escaping.
func plain(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

// object marshals JSON object key-value pairs in deterministic insertion order.
type object []pair

// pair is one key-value entry in an ordered JSON object.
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

// jsonText encodes value as pretty-printed JSON without HTML escaping or a trailing newline.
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

// oneOrMany unwraps a single-element slice to its element for --json command output.
func oneOrMany(values []object) any {
	if len(values) == 1 {
		return values[0]
	}
	return values
}

// seconds converts a timestamp to Unix seconds, or nil if zero.
func seconds(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return at.Unix()
}

// some returns n, or nil when zero.
func some[T int | int64](n T) any {
	if n == 0 {
		return nil
	}
	return n
}

// held returns values, or nil when empty.
func held[T any](values map[string]T) any {
	if len(values) == 0 {
		return nil
	}
	return values
}

// tables formats board export/import row counts in canonical table order.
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

// taskDict builds the --json representation of a task, including live lock and local-dispatcher status.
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

// runDict builds the --json representation of a run. A listed run has its timestamps before its summary and error fields.
func runDict(run board.Run, listed bool) object {
	var out object
	if listed {
		out = object{{"id", run.ID}, {"profile", strs.Nullable(run.Profile)}, {"outcome", strs.Nullable(run.Outcome)},
			{"started_at", seconds(run.Started)}, {"ended_at", seconds(run.Ended)}, {"summary", strs.Nullable(run.Summary)},
			{"error", strs.Nullable(run.Error)}, {"metadata", held(run.Metadata)}, {"session", strs.Nullable(run.Session)},
			{"lane", run.Lane}}
	} else {
		out = object{{"id", run.ID}, {"profile", strs.Nullable(run.Profile)}, {"outcome", strs.Nullable(run.Outcome)},
			{"summary", strs.Nullable(run.Summary)}, {"error", strs.Nullable(run.Error)}, {"metadata", held(run.Metadata)},
			{"started_at", seconds(run.Started)}, {"ended_at", seconds(run.Ended)}, {"session", strs.Nullable(run.Session)},
			{"lane", run.Lane}}
	}
	// A hand claim also reports who holds it and when its lease runs out.
	if run.Lease > 0 {
		out = append(out, pair{"claim", run.Claim}, pair{"claim_expires", seconds(run.Expires)})
	}
	return out
}

// diagnosisDict builds the --json representation of a task diagnostic warning.
func diagnosisDict(diagnosis board.Diagnosis) object {
	actions := make([]object, len(diagnosis.Actions))
	for i, action := range diagnosis.Actions {
		payload := object{}
		if action.Command != "" {
			payload = append(payload, pair{"command", action.Command})
		}
		if action.Slash != "" {
			payload = append(payload, pair{"slash", action.Slash})
		}
		if action.Workspace != "" {
			payload = append(payload, pair{"workspace", action.Workspace})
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

// boardDict builds the --json representation of a board for boards list.
func (v *Verbs) boardDict(ctx context.Context, found board.Board, current string) object {
	counts := v.counts(ctx, found, true)
	if counts == nil {
		counts = map[string]int{}
	}
	return object{{"slug", found.Slug}, {"name", found.Name}, {"description", found.Description},
		{"default_workdir", strs.Nullable(found.Workdir)}, {"project_id", strs.Nullable(found.Project)},
		{"created_at", some(found.Created)},
		{"archived", found.Archived}, {"db_path", v.file(found.Slug)}, {"is_current", found.Slug == current}, {"counts", counts},
		{"total", total(counts)}}
}

// carried formats an event payload as a space-prefixed JSON string, or empty if nil/empty.
func carried(payload map[string]any) string {
	if len(payload) == 0 {
		return ""
	}
	return " " + jsonOf(payload)
}

// indented prefixes text with lead and aligns subsequent lines under the start of text.
func indented(lead, text string) string {
	return lead + strings.ReplaceAll(strings.TrimSpace(text), "\n", "\n"+strings.Repeat(" ", utf8.RuneCountInString(lead)))
}

// datum formats a diagnostic data field value for slash replies.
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

// warned formats diagnostic entries, data fields, and suggested actions as indented lines for slash replies.
func warned(diagnoses []board.Diagnosis, indent string, kinds bool) []string {
	var lines []string
	for _, diagnosis := range diagnoses {
		head := diagnosis.Title
		if kinds {
			head = diagnosis.Kind + ": " + diagnosis.Title
		}
		mark := severityMark(diagnosis.Severity)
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

// took formats a duration compactly in seconds, minutes, or tenths of an hour.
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

// plural returns "s" unless n is 1.
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// joined joins words with single spaces and trims outer whitespace.
func joined(words []string) string {
	return strings.TrimSpace(strings.Join(words, " "))
}

// suffix prefixes a non-empty reason with ": ".
func suffix(reason string) string {
	if reason == "" {
		return ""
	}
	return ": " + reason
}
