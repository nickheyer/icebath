package board

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The worker context's budgets keep it within the model's context: how many closed attempts and comments it shows, and how many
// characters it shows for a summary, error or metadata, for the body and for one comment. Text past a budget is cut with a marker that
// says how much was left out.
const (
	contextAttempts = 10
	contextComments = 30
	contextField    = 4 << 10
	contextBody     = 8 << 10
	contextComment  = 2 << 10
)

// Time a worker's commands are given less than the task's own limit, so a command never outlasts the task: the dispatcher raises the
// limit of the worker's commands by it, and the worker context tells the limit it comes to
const TerminalGrace = 30 * time.Second

// What a worker of the task reads first, in Markdown: the task and where it works, its attachments, its earlier attempts, the results of
// its done parents, the recent work of its assignee on other tasks and its comments, each part cut to its limit
func (s *Store) Context(ctx context.Context, id string) (string, error) {
	task, err := s.Task(ctx, id)
	if err != nil {
		return "", err
	}
	attachments, err := s.Attachments(ctx, id)
	if err != nil {
		return "", err
	}
	runs, err := s.Runs(ctx, id)
	if err != nil {
		return "", err
	}
	parents, err := s.Parents(ctx, id)
	if err != nil {
		return "", err
	}
	comments, err := s.Comments(ctx, id)
	if err != nil {
		return "", err
	}
	now := time.Now()
	var lines []string
	add := func(more ...string) { lines = append(lines, more...) }
	add("# Kanban task "+task.ID+": "+task.Title, "", "Assignee: "+cmp.Or(task.Assignee, "(unassigned)"), "Status:   "+task.Status)
	if task.Tenant != "" {
		add("Tenant:   " + task.Tenant)
	}
	add(fmt.Sprintf("Workspace: %s @ %s", cmp.Or(task.Workspace.Kind, Scratch), cmp.Or(task.Workspace.Path, "(unresolved)")))
	if task.Project != "" {
		add("Project:  " + s.boards.ProjectName(task.Project))
	}
	if task.MaxRuntime > 0 {
		// The worker's commands may run as long as the task less the grace, when that is longer than the profile lets them
		timeout := max(s.settings(task.Assignee).GetDuration(terminalconfig.Timeout), task.MaxRuntime-TerminalGrace, time.Second)
		add(fmt.Sprintf("Max runtime: %ds", int64(task.MaxRuntime/time.Second)))
		add(fmt.Sprintf("Terminal timeout: %ds", int64(timeout/time.Second)))
	}
	if task.Workspace.Branch != "" {
		add("Branch:   " + task.Workspace.Branch)
	}
	add("")
	if strings.TrimSpace(task.Body) != "" {
		add("## Body", contextCap(task.Body, contextBody), "")
	}
	if len(attachments) > 0 {
		add("## Attachments", "Files attached to this task. Read them with the file/terminal tools at the absolute paths below:")
		for _, attachment := range attachments {
			kind, size := "", ""
			if attachment.Type != "" {
				kind = ", " + attachment.Type
			}
			if attachment.Size != 0 {
				size = fmt.Sprintf(", %d KB", max((attachment.Size+1023)/1024, 1))
			}
			add(fmt.Sprintf("- `%s`%s%s → `%s`", attachment.Name, kind, size, attachment.Path))
		}
		add("")
	}
	var ended []Run
	for _, run := range runs {
		if !run.Ended.IsZero() {
			ended = append(ended, run)
		}
	}
	if shown, note := contextTail(ended, contextAttempts, "attempt"); len(shown) > 0 {
		add("## Prior attempts on this task")
		if note != "" {
			add(note)
		}
		first := len(ended) - len(shown) + 1
		for i, run := range shown {
			add(fmt.Sprintf("### Attempt %d — %s (%s, %s)", first+i, cmp.Or(run.Outcome, "ended"), cmp.Or(run.Profile, "(unknown)"),
				contextStamp(run.Started, now)))
			if strings.TrimSpace(run.Summary) != "" {
				add(contextCap(run.Summary, contextField))
			}
			if strings.TrimSpace(run.Error) != "" {
				add("_error_: " + contextCap(run.Error, contextField))
			}
			if line := contextMetadata(run.Metadata); line != "" {
				add(line)
			}
			add("")
		}
	}
	slices.SortFunc(parents, func(a, b Task) int { return strings.Compare(a.ID, b.ID) })
	wrote := false
	for _, parent := range parents {
		if parent.Status != Done {
			continue
		}
		parentRuns, err := s.Runs(ctx, parent.ID)
		if err != nil {
			return "", err
		}
		var closing Run
		found := false
		for _, run := range parentRuns {
			if run.Outcome == OutcomeCompleted && (!found || run.Started.After(closing.Started)) {
				closing, found = run, true
			}
		}
		if !wrote {
			add("## Parent task results", "_Handoffs from upstream tasks, captured when each parent completed (see age below). These are "+
				"point-in-time snapshots, not live state. If a result drives your current work and it's not recent, re-verify against "+
				"the source before acting on it as current._")
			wrote = true
		}
		completed := parent.Completed
		if found && !closing.Ended.IsZero() {
			completed = closing.Ended
		}
		heading := "### " + parent.ID
		if age := contextAge(completed, now); age != "" {
			heading += " (completed " + age + ")"
		}
		add(heading)
		switch {
		case found && strings.TrimSpace(closing.Summary) != "":
			add(contextCap(closing.Summary, contextField))
		case strings.TrimSpace(parent.Result) != "":
			add(contextCap(parent.Result, contextField))
		default:
			add("(no result recorded)")
		}
		if line := contextMetadata(closing.Metadata); found && line != "" {
			add(line)
		}
		add("")
	}
	if task.Assignee != "" {
		recent, err := s.recentWork(ctx, task, now)
		if err != nil {
			return "", err
		}
		if len(recent) > 0 {
			add("## Recent work by @" + task.Assignee)
			add(recent...)
			add("")
		}
	}
	if shown, note := contextTail(comments, contextComments, "comment"); len(shown) > 0 {
		add("## Comment thread")
		if note != "" {
			add(note)
		}
		for _, comment := range shown {
			add(fmt.Sprintf("comment from worker `%s` at %s:", strings.ReplaceAll(comment.Author, "`", ""), contextStamp(comment.At, now)),
				contextCap(comment.Body, contextComment), "")
		}
	}
	return strings.TrimRightFunc(strings.Join(lines, "\n"), unicode.IsSpace) + "\n", nil
}

// Lines of the five runs the assignee of the task completed last on other tasks of the board, newest first
func (s *Store) recentWork(ctx context.Context, task Task, now time.Time) ([]string, error) {
	var lines []string
	err := s.read(ctx, func(q sqlitex.Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT t.id, t.title, r.summary, r.ended_at FROM task_runs r JOIN tasks t ON r.task_id = t.id `+
			`WHERE r.profile = ? AND r.task_id != ? AND r.outcome = ? ORDER BY r.ended_at DESC LIMIT 5`, task.Assignee, task.ID,
			OutcomeCompleted)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, title, summary string
			var ended sql.NullInt64
			if err := rows.Scan(&id, &title, &summary, &ended); err != nil {
				return err
			}
			lines = append(lines, fmt.Sprintf("- %s — %s (%s): %s", id, title, contextStamp(timeOf(ended), now),
				cmp.Or(contextCap(strs.Line(summary), contextField), "(no summary)")))
		}
		return rows.Err()
	})
	return lines, err
}

// The newest items up to the limit, and the note of how many earlier ones were left out, empty when none was
func contextTail[T any](items []T, limit int, noun string) ([]T, string) {
	omitted := len(items) - limit
	if omitted <= 0 {
		return items, ""
	}
	if omitted != 1 {
		noun += "s"
	}
	return items[omitted:], fmt.Sprintf("_(%d earlier %s omitted, showing most recent %d)_", omitted, noun, limit)
}

// The text trimmed, cut at the limit of characters with a note of how many more there were
func contextCap(text string, limit int) string {
	text = strings.TrimSpace(text)
	if count := utf8.RuneCountInString(text); count > limit {
		return string([]rune(text)[:limit]) + fmt.Sprintf("... [truncated, %d chars omitted]", count-limit)
	}
	return text
}

// The local date and minute of the time, with how long ago it was
func contextStamp(at, now time.Time) string {
	if at.IsZero() {
		return "(unknown)"
	}
	shown := at.Local().Format("2006-01-02 15:04")
	if age := contextAge(at, now); age != "" {
		shown += ", " + age
	}
	return shown
}

// How long ago the time was: just now, minutes, hours or days. Empty for no time
func contextAge(at, now time.Time) string {
	if at.IsZero() {
		return ""
	}
	switch delta := now.Unix() - at.Unix(); {
	case delta < 60:
		return "just now"
	case delta < 3600:
		return fmt.Sprintf("%dm ago", delta/60)
	case delta < 86400:
		return fmt.Sprintf("%dh ago", delta/3600)
	default:
		return fmt.Sprintf("%dd ago", delta/86400)
	}
}

// The metadata of a run as one line of JSON, cut at the limit of a field. Empty for none. Every text, key and number in it that holds a
// credential is masked as redact.Structured masks it, the values every profile holds among them, as a run of any profile of the board
// wrote it and a worker of any profile reads it: the shape is kept, so a secret under any key is masked whole while the safe values beside
// it stay, and metadata the redaction cannot vouch for shows as its content-free mark. Masked before it is cut, so no part of a secret is
// left where the cut falls
func contextMetadata(metadata map[string]any) string {
	if len(metadata) == 0 {
		return ""
	}
	text, err := spacedJSON(redact.Structured("", metadata))
	if err != nil {
		return ""
	}
	return "_metadata_: `" + contextCap(text, contextField) + "`"
}

// JSON of the value as the board writes it for people and models to read: keys sorted, a space after every colon and comma, nothing
// escaped for HTML
func spacedJSON(value any) (string, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	var out strings.Builder
	quoted, escaped := false, false
	for _, c := range bytes.TrimRight(buffer.Bytes(), "\n") {
		out.WriteByte(c)
		switch {
		case escaped:
			escaped = false
		case quoted && c == '\\':
			escaped = true
		case c == '"':
			quoted = !quoted
		case !quoted && (c == ':' || c == ','):
			out.WriteByte(' ')
		}
	}
	return out.String(), nil
}
