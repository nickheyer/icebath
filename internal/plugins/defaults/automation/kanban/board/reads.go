package board

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Which tasks a list takes. Empty fields take every task
type Filter struct {
	Assignee, Status, Tenant, Session string
	// Project the tasks are linked to, by its id
	Project string
	// Only the tasks linked to no project
	Unlinked bool
	// Archived tasks too
	Archived bool
	// assignee, completed-desc, created, created-desc, priority, priority-desc, status, title or updated. Priority-desc then created
	// for none
	Sort  string
	Limit int
}

// Orders a list may be sorted in, by the word that names each. A word ending -desc puts the highest or newest first
var sorts = map[string]string{
	"assignee":       "assignee ASC, created_at ASC, id ASC",
	"completed-desc": "completed_at DESC NULLS LAST, id DESC",
	"created":        "created_at ASC, id ASC",
	"created-desc":   "created_at DESC, id DESC",
	"priority":       "priority ASC, created_at ASC, id ASC",
	"priority-desc":  "priority DESC, created_at ASC, id ASC",
	"status":         "status ASC, created_at ASC, id ASC",
	"title":          "title ASC, id ASC",
	"updated":        "started_at DESC NULLS LAST, created_at DESC, id DESC",
}

// Columns of comments in the order scanComment reads them
const commentColumns = "id, task_id, author, body, created_at, run_id"

// Columns of events joined to their tasks, task_events as e and tasks as t, in the order scanEvent reads them
const eventColumns = "e.id, e.task_id, e.run_id, e.kind, e.payload, e.created_at, t.title, t.assignee"

// Comment of a row read with commentColumns
func scanComment(row scanner) (Comment, error) {
	var c Comment
	var at int64
	var run sql.NullInt64
	if err := row.Scan(&c.ID, &c.Task, &c.Author, &c.Body, &at, &run); err != nil {
		return Comment{}, err
	}
	c.At, c.Run = time.Unix(at, 0), run.Int64
	return c, nil
}

// Event of a row read with eventColumns
func scanEvent(row scanner) (Event, error) {
	var e Event
	var run sql.NullInt64
	var payload string
	var at int64
	if err := row.Scan(&e.ID, &e.Task, &run, &e.Kind, &payload, &at, &e.Title, &e.Assignee); err != nil {
		return Event{}, err
	}
	e.Run, e.Payload, e.At = run.Int64, jsonMap(payload), time.Unix(at, 0)
	return e, nil
}

// Rows a query gives, each made by the scan, in the order of the query
func rowsOf[T any](ctx context.Context, q sqlitex.Querier, scan func(row scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// Rows the query gives on a connection of the store's own
func listed[T any](ctx context.Context, s *Store, scan func(row scanner) (T, error), query string, args ...any) ([]T, error) {
	var out []T
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = rowsOf(ctx, q, scan, query, args...)
		return err
	})
	return out, err
}

// Task of the id, ErrNoTask when there is none
func (s *Store) Task(ctx context.Context, id string) (Task, error) {
	var task Task
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		task, err = scanTask(q.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, strings.TrimSpace(id)))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, ErrNoTask
	}
	return task, err
}

// Tasks the filter takes, in the order it names
func (s *Store) Tasks(ctx context.Context, filter Filter) ([]Task, error) {
	query, args, err := filter.query(taskColumns)
	if err != nil {
		return nil, err
	}
	return listed(ctx, s, scanTask, query, args...)
}

// A task with how many tasks it waits on and how many wait on it
type Counted struct {
	Task
	Parents, Children int
}

// How many links each task read from tasks has, as the child of one and as the parent of one, as the links of the board count them
const linkCounts = ", (SELECT COUNT(*) FROM task_links l WHERE l.child_id = tasks.id), " +
	"(SELECT COUNT(*) FROM task_links l WHERE l.parent_id = tasks.id)"

// How many tasks each task read from tasks waits on and how many wait on it, as Parents and Children list them
const relatedCounts = ", (SELECT COUNT(*) FROM task_links l WHERE l.child_id = tasks.id AND EXISTS (SELECT 1 FROM tasks p WHERE p.id = " +
	"l.parent_id)), (SELECT COUNT(*) FROM task_links l WHERE l.parent_id = tasks.id AND EXISTS (SELECT 1 FROM tasks c WHERE c.id = l.child_id))"

// A row whose last columns go into the places given, after those the scan of its own asks for
type trailing struct {
	row  scanner
	more []any
}

func (t trailing) Scan(dest ...any) error {
	return t.row.Scan(append(dest, t.more...)...)
}

// Task of a row read with taskColumns and then its two counts of links
func scanCounted(row scanner) (Counted, error) {
	var counted Counted
	task, err := scanTask(trailing{row: row, more: []any{&counted.Parents, &counted.Children}})
	if err != nil {
		return Counted{}, err
	}
	counted.Task = task
	return counted, nil
}

// Tasks the filter takes, in the order it names, each with its links counted as the links of the board count them, in one read
func (s *Store) Listed(ctx context.Context, filter Filter) ([]Counted, error) {
	query, args, err := filter.query(taskColumns + linkCounts)
	if err != nil {
		return nil, err
	}
	return listed(ctx, s, scanCounted, query, args...)
}

// Query of the columns of the tasks the filter takes, read from tasks in the order it names, and its arguments. An error the user reads
// for a status or an order that is none
func (filter Filter) query(columns string) (string, []any, error) {
	status := strings.ToLower(strings.TrimSpace(filter.Status))
	if status != "" && !slices.Contains(Statuses, status) {
		return "", nil, fmt.Errorf("A task's status is one of %s, and %s is none of them.", strs.Or(Statuses), filter.Status)
	}
	query := `SELECT ` + columns + ` FROM tasks WHERE 1 = 1`
	var args []any
	// A profile is named in lower case, however it was typed
	assignee := strings.ToLower(filter.Assignee)
	for _, field := range []struct{ column, value string }{{"assignee", assignee}, {"status", status}, {"tenant", filter.Tenant},
		{"session", filter.Session}, {"project", filter.Project}} {
		if value := strings.TrimSpace(field.value); value != "" {
			query += " AND " + field.column + " = ?"
			args = append(args, value)
		}
	}
	if filter.Unlinked {
		query += " AND project = ''"
	}
	if !filter.Archived && status != Archived {
		query += " AND status != 'archived'"
	}
	order := sorts["priority-desc"]
	if word := strings.ToLower(strings.TrimSpace(filter.Sort)); word != "" {
		clause, ok := sorts[word]
		if !ok {
			return "", nil, fmt.Errorf("A list is sorted by one of %s, and %s is none of them.", strs.Or(slices.Sorted(maps.Keys(sorts))),
				filter.Sort)
		}
		order = clause
	}
	query += " ORDER BY " + order
	if filter.Limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", filter.Limit)
	}
	return query, args, nil
}

// Tasks of the status no attempt holds, highest priority first then oldest, for the lanes of a pass
func (s *Store) Lane(ctx context.Context, status string) ([]Task, error) {
	return listed(ctx, s, scanTask, `SELECT `+taskColumns+` FROM tasks WHERE status = ? AND claim = '' ORDER BY `+sorts["priority-desc"],
		status)
}

// Tasks the task waits on, oldest first
func (s *Store) Parents(ctx context.Context, id string) ([]Task, error) {
	return listed(ctx, s, scanTask, `SELECT `+taskColumns+` FROM tasks WHERE id IN (SELECT parent_id FROM task_links WHERE child_id = ?) `+
		`ORDER BY created_at ASC, id ASC`, id)
}

// Tasks that wait on the task, oldest first
func (s *Store) Children(ctx context.Context, id string) ([]Task, error) {
	return listed(ctx, s, scanTask, `SELECT `+taskColumns+` FROM tasks WHERE id IN (SELECT child_id FROM task_links WHERE parent_id = ?) `+
		`ORDER BY created_at ASC, id ASC`, id)
}

// What the page of a task shows around it: the tasks it waits on and those that wait on it, oldest first, each with its links counted as
// Parents and Children list them. Its comments, runs and attachments, oldest first. Its warnings, most urgent first. And whether an
// attempt holds it now
type Around struct {
	Parents, Children []Counted
	Comments          []Comment
	Runs              []Run
	Attachments       []Attachment
	Warnings          []Diagnosis
	Alive             bool
}

// What is around the task as read now, on one connection, its warnings worked out from those reads as Diagnose works out those of one task
func (s *Store) Around(ctx context.Context, task Task, health Health) (Around, error) {
	health = health.bounded()
	var around Around
	var events []Event
	var edges []taskLink
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		if around.Parents, err = rowsOf(ctx, q, scanCounted, `SELECT `+taskColumns+relatedCounts+` FROM tasks WHERE id IN `+
			`(SELECT parent_id FROM task_links WHERE child_id = ?) ORDER BY created_at ASC, id ASC`, task.ID); err != nil {
			return err
		}
		if around.Children, err = rowsOf(ctx, q, scanCounted, `SELECT `+taskColumns+relatedCounts+` FROM tasks WHERE id IN `+
			`(SELECT child_id FROM task_links WHERE parent_id = ?) ORDER BY created_at ASC, id ASC`, task.ID); err != nil {
			return err
		}
		if around.Comments, err = rowsOf(ctx, q, scanComment, `SELECT `+commentColumns+` FROM task_comments WHERE task_id = ? ORDER BY id ASC`,
			task.ID); err != nil {
			return err
		}
		if around.Runs, err = rowsOf(ctx, q, scanRun, `SELECT `+runColumns+` FROM task_runs WHERE task_id = ? ORDER BY id ASC`,
			task.ID); err != nil {
			return err
		}
		if around.Attachments, err = rowsOf(ctx, q, scanAttachment, `SELECT `+attachmentColumns+` FROM task_attachments WHERE task_id = ? `+
			`ORDER BY id ASC`, task.ID); err != nil {
			return err
		}
		if events, err = symptomEvents(ctx, q, `task_id = ?`, []any{task.ID}); err != nil {
			return err
		}
		edges, err = linksOf(ctx, q, task.ID)
		return err
	})
	if err != nil {
		return Around{}, err
	}
	around.Alive = task.Status == Running && s.Alive(task.ID)
	around.Warnings = s.judge(ctx, []Task{task}, events, around.Runs, edges, health, func(Task) bool { return around.Alive })
	return around, nil
}

// Comments of the task, oldest first
func (s *Store) Comments(ctx context.Context, id string) ([]Comment, error) {
	return listed(ctx, s, scanComment, `SELECT `+commentColumns+` FROM task_comments WHERE task_id = ? ORDER BY id ASC`, id)
}

// Runs of the task, oldest first
func (s *Store) Runs(ctx context.Context, id string) ([]Run, error) {
	return listed(ctx, s, scanRun, `SELECT `+runColumns+` FROM task_runs WHERE task_id = ? ORDER BY id ASC`, id)
}

// Run of the id
func (s *Store) Run(ctx context.Context, id int64) (Run, error) {
	var run Run
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		run, err = scanRun(q.QueryRowContext(ctx, `SELECT `+runColumns+` FROM task_runs WHERE id = ?`, id))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, errNoRun
	}
	return run, err
}

// Which events a read takes: of a task or of the board, after a cursor, of some kinds and people
type EventQuery struct {
	Task, Assignee, Tenant string
	Kinds                  []string
	After                  int64
	Limit                  int
}

// Events oldest first: the newest page for no cursor, otherwise those after it up to the newest at the start of the read. And the next
// cursor
func (s *Store) Events(ctx context.Context, query EventQuery) ([]Event, int64, error) {
	limit := query.Limit
	if limit <= 0 {
		limit = 200
	}
	var where []string
	var args []any
	for _, field := range []struct{ column, value string }{{"e.task_id", query.Task}, {"t.assignee", strings.ToLower(query.Assignee)},
		{"t.tenant", query.Tenant}} {
		if value := strings.TrimSpace(field.value); value != "" {
			where = append(where, field.column+" = ?")
			args = append(args, value)
		}
	}
	if len(query.Kinds) > 0 {
		where = append(where, "e.kind IN ("+marks(len(query.Kinds))+")")
		for _, kind := range query.Kinds {
			args = append(args, kind)
		}
	}
	var out []Event
	var cursor int64
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var newest int64
		if err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM task_events`).Scan(&newest); err != nil {
			return err
		}
		cursor = max(newest, query.After)
		bounds := append([]any{query.After, newest}, args...)
		statement := `SELECT ` + eventColumns + ` FROM task_events e JOIN tasks t ON t.id = e.task_id WHERE e.id > ? AND e.id <= ?`
		for _, clause := range where {
			statement += " AND " + clause
		}
		if query.After > 0 {
			statement += ` ORDER BY e.id ASC LIMIT ?`
		} else {
			statement += ` ORDER BY e.id DESC LIMIT ?`
		}
		var err error
		if out, err = rowsOf(ctx, q, scanEvent, statement, append(bounds, limit)...); err != nil {
			return err
		}
		switch {
		case query.After == 0:
			slices.Reverse(out)
		case len(out) == limit:
			// The rest come with the next read
			cursor = out[len(out)-1].ID
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, cursor, nil
}

// How many tasks of the board each status holds, the archived ones counted too when asked
func (s *Store) Counts(ctx context.Context, archived bool) (map[string]int, error) {
	query, args := `SELECT status, COUNT(*) FROM tasks GROUP BY status`, []any(nil)
	if !archived {
		query, args = `SELECT status, COUNT(*) FROM tasks WHERE status != ? GROUP BY status`, []any{Archived}
	}
	counts := map[string]int{}
	err := s.read(ctx, func(q sqlitex.Querier) error {
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var status string
			var n int
			if err := rows.Scan(&status, &n); err != nil {
				return err
			}
			counts[status] = n
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return counts, nil
}

// Counts by status and by assignee, and how long the oldest ready task waited
type Stats struct {
	ByStatus    map[string]int
	ByAssignee  map[string]map[string]int
	OldestReady time.Duration
}

// Counts of the tasks of the board that are not archived, by status and by the profile each names, and how long ago the oldest ready one
// was made
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	counts, err := s.Counts(ctx, false)
	if err != nil {
		return Stats{}, err
	}
	stats := Stats{ByStatus: counts, ByAssignee: map[string]map[string]int{}}
	err = s.read(ctx, func(q sqlitex.Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT assignee, status, COUNT(*) FROM tasks WHERE status != ? AND assignee != '' `+
			`GROUP BY assignee, status`, Archived)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var assignee, status string
			var n int
			if err := rows.Scan(&assignee, &status, &n); err != nil {
				return err
			}
			if stats.ByAssignee[assignee] == nil {
				stats.ByAssignee[assignee] = map[string]int{}
			}
			stats.ByAssignee[assignee][status] = n
		}
		if err := rows.Err(); err != nil {
			return err
		}
		var oldest sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT MIN(created_at) FROM tasks WHERE status = ?`, Ready).Scan(&oldest); err != nil {
			return err
		}
		if oldest.Valid {
			stats.OldestReady = max(time.Since(time.Unix(oldest.Int64, 0)), 0).Truncate(time.Second)
		}
		return nil
	})
	if err != nil {
		return Stats{}, err
	}
	return stats, nil
}

// A profile the board knows: whether it is on this computer, and its tasks by status
type Assignee struct {
	Name   string
	OnDisk bool
	Counts map[string]int
}

// Profiles of this computer and those tasks name, by name
func (s *Store) Assignees(ctx context.Context) ([]Assignee, error) {
	stats, err := s.Stats(ctx)
	if err != nil {
		return nil, err
	}
	here := map[string]bool{}
	for _, name := range s.boards.Profiles() {
		here[name] = true
	}
	names := slices.Sorted(maps.Keys(here))
	for name := range stats.ByAssignee {
		if !here[name] {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	out := make([]Assignee, len(names))
	for i, name := range names {
		counts := stats.ByAssignee[name]
		if counts == nil {
			counts = map[string]int{}
		}
		out[i] = Assignee{Name: name, OnDisk: here[name], Counts: counts}
	}
	return out, nil
}
