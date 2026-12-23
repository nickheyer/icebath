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

	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Filter selects tasks returned by list queries. A zero field matches every task.
type Filter struct {
	Assignee, Status, Tenant, Session string
	// Filter to tasks linked to this project ID.
	Project string
	// Match only tasks without a project.
	Unlinked bool
	// Include archived tasks.
	Archived bool
	// Sort key (assignee, completed-desc, created, created-desc, priority, priority-desc, status, title, updated), priority-desc when empty.
	Sort  string
	Limit int
}

// priorityOrder is the SQL ORDER BY clause for the priority-desc sort, the default for Filter.Sort.
const priorityOrder = "priority DESC, created_at ASC, id ASC"

// SQL ORDER BY clauses for Filter.Sort names, in name order.
var sorts = []struct{ name, clause string }{
	{"assignee", "assignee ASC, created_at ASC, id ASC"},
	{"completed-desc", "completed_at DESC NULLS LAST, id DESC"},
	{"created", "created_at ASC, id ASC"},
	{"created-desc", "created_at DESC, id DESC"},
	{"priority", "priority ASC, created_at ASC, id ASC"},
	{"priority-desc", priorityOrder},
	{"status", "status ASC, created_at ASC, id ASC"},
	{"title", "title ASC, id ASC"},
	{"updated", "started_at DESC NULLS LAST, created_at DESC, id DESC"},
}

// sortClause returns the SQL ORDER BY clause for a Filter.Sort name and whether the name is one of sorts.
func sortClause(name string) (string, bool) {
	for _, sort := range sorts {
		if sort.name == name {
			return sort.clause, true
		}
	}
	return "", false
}

// sortNames returns the Filter.Sort names in sorted order.
func sortNames() []string {
	names := make([]string, len(sorts))
	for i, sort := range sorts {
		names[i] = sort.name
	}
	slices.Sort(names)
	return names
}

// SQL columns matching scanComment field order.
const commentColumns = "id, task_id, author, body, created_at, run_id"

// SQL columns for joined event/task queries matching scanEvent.
const eventColumns = "e.id, e.task_id, e.run_id, e.kind, e.payload, e.created_at, t.title, t.assignee"

// scanComment scans a row selected with commentColumns into a Comment.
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

// scanEvent scans a row selected with eventColumns into an Event.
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

// rowsOf executes query and scans all result rows with scan.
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

// listed runs rowsOf inside a Store read transaction.
func listed[T any](ctx context.Context, s *Store, scan func(row scanner) (T, error), query string, args ...any) ([]T, error) {
	var out []T
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = rowsOf(ctx, q, scan, query, args...)
		return err
	})
	return out, err
}

// Task returns a single task by ID, or ErrNoTask if missing.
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

// Tasks returns tasks matching filter in the requested sort order.
func (s *Store) Tasks(ctx context.Context, filter Filter) ([]Task, error) {
	query, args, err := filter.query(taskColumns)
	if err != nil {
		return nil, err
	}
	return listed(ctx, s, scanTask, query, args...)
}

// Counted pairs a Task with its parent and child dependency counts, the parents not yet done, and the lane of its open run.
type Counted struct {
	Task
	Parents, Children int
	// Parents neither done nor archived, which hold back promote and complete.
	Open int
	// Lane of the task's open run (ready or review), or empty without one.
	Lane string
}

// SQL subqueries counting the parents not yet done and reading the lane of the open run, shared by linkCounts and relatedCounts.
const openCounts = ", (SELECT COUNT(*) FROM task_links l JOIN tasks p ON p.id = l.parent_id WHERE l.child_id = tasks.id AND " +
	"p.status NOT IN ('done','archived')), COALESCE((SELECT r.lane FROM task_runs r WHERE r.id = tasks.current_run AND r.ended_at IS NULL), '')"

// SQL subqueries counting parent and child edges in task_links.
const linkCounts = ", (SELECT COUNT(*) FROM task_links l WHERE l.child_id = tasks.id), " +
	"(SELECT COUNT(*) FROM task_links l WHERE l.parent_id = tasks.id)" + openCounts

// SQL subqueries counting existing parent and child task records.
const relatedCounts = ", (SELECT COUNT(*) FROM task_links l WHERE l.child_id = tasks.id AND EXISTS (SELECT 1 FROM tasks p WHERE p.id = " +
	"l.parent_id)), (SELECT COUNT(*) FROM task_links l WHERE l.parent_id = tasks.id AND EXISTS (SELECT 1 FROM tasks c WHERE c.id = " +
	"l.child_id))" + openCounts

// trailing appends extra scan destinations after the primary columns.
type trailing struct {
	row  scanner
	more []any
}

func (t trailing) Scan(dest ...any) error {
	return t.row.Scan(append(dest, t.more...)...)
}

// scanCounted scans a task row followed by its parent and child link counts, its open parent count, and its open run lane.
func scanCounted(row scanner) (Counted, error) {
	var counted Counted
	task, err := scanTask(trailing{row: row, more: []any{&counted.Parents, &counted.Children, &counted.Open, &counted.Lane}})
	if err != nil {
		return Counted{}, err
	}
	counted.Task = task
	return counted, nil
}

// Listed returns tasks matching filter with dependency counts in a single query.
func (s *Store) Listed(ctx context.Context, filter Filter) ([]Counted, error) {
	query, args, err := filter.query(taskColumns + linkCounts)
	if err != nil {
		return nil, err
	}
	return listed(ctx, s, scanCounted, query, args...)
}

// query builds a parameterized SELECT statement and validates Filter.Status and Filter.Sort.
func (filter Filter) query(columns string) (string, []any, error) {
	status := strings.ToLower(strings.TrimSpace(filter.Status))
	if status != "" && !slices.Contains(Statuses, status) {
		return "", nil, fmt.Errorf("Task status must be one of %s, got %s.", strs.Or(Statuses), filter.Status)
	}
	query := `SELECT ` + columns + ` FROM tasks WHERE 1 = 1`
	var args []any
	// Normalize profile names to lowercase.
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
	order := priorityOrder
	if word := strings.ToLower(strings.TrimSpace(filter.Sort)); word != "" {
		clause, ok := sortClause(word)
		if !ok {
			return "", nil, fmt.Errorf("Sort order must be one of %s, got %s.", strs.Or(sortNames()), filter.Sort)
		}
		order = clause
	}
	query += " ORDER BY " + order
	if filter.Limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", filter.Limit)
	}
	return query, args, nil
}

// Lane returns unclaimed tasks in status ordered by descending priority then age.
func (s *Store) Lane(ctx context.Context, status string) ([]Task, error) {
	return listed(ctx, s, scanTask, `SELECT `+taskColumns+` FROM tasks WHERE status = ? AND claim = '' ORDER BY `+priorityOrder,
		status)
}

// Parents returns parent dependency tasks for id oldest first.
func (s *Store) Parents(ctx context.Context, id string) ([]Task, error) {
	return listed(ctx, s, scanTask, `SELECT `+taskColumns+` FROM tasks WHERE id IN (SELECT parent_id FROM task_links WHERE child_id = ?) `+
		`ORDER BY created_at ASC, id ASC`, id)
}

// Children returns child dependent tasks for id oldest first.
func (s *Store) Children(ctx context.Context, id string) ([]Task, error) {
	return listed(ctx, s, scanTask, `SELECT `+taskColumns+` FROM tasks WHERE id IN (SELECT child_id FROM task_links WHERE parent_id = ?) `+
		`ORDER BY created_at ASC, id ASC`, id)
}

// Around contains related dependencies, comments, runs, attachments, diagnostics, and live lock state for a task.
type Around struct {
	Parents, Children []Counted
	Comments          []Comment
	Runs              []Run
	Attachments       []Attachment
	Warnings          []Diagnosis
	Alive             bool
}

// Around loads all related records and evaluates diagnostics for task in one read.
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

// Comments returns comments on task id oldest first.
func (s *Store) Comments(ctx context.Context, id string) ([]Comment, error) {
	return listed(ctx, s, scanComment, `SELECT `+commentColumns+` FROM task_comments WHERE task_id = ? ORDER BY id ASC`, id)
}

// Runs returns execution runs for task id oldest first.
func (s *Store) Runs(ctx context.Context, id string) ([]Run, error) {
	return listed(ctx, s, scanRun, `SELECT `+runColumns+` FROM task_runs WHERE task_id = ? ORDER BY id ASC`, id)
}

// Working returns the open runs of running tasks, oldest first: the workers busy right now.
func (s *Store) Working(ctx context.Context) ([]Run, error) {
	return listed(ctx, s, scanRun, `SELECT `+runColumns+` FROM task_runs WHERE ended_at IS NULL AND task_id IN `+
		`(SELECT id FROM tasks WHERE status = ?) ORDER BY started_at ASC, id ASC`, Running)
}

// Missing reports whether err means a run was not found on the board.
func Missing(err error) bool { return errors.Is(err, errNoRun) }

// Run returns a single run by ID, or errNoRun if missing.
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

// EventQuery filters and paginates task events.
type EventQuery struct {
	Task, Assignee, Tenant string
	Kinds                  []string
	After                  int64
	Limit                  int
	// Onward reads the events after After oldest first also when After is 0, the cursor of a board that had no events, instead of the
	// newest page
	Onward bool
}

// Keys of board_meta: the board's event history, and the highest event ID GC pruned.
const (
	metaHistory = "history"
	metaHorizon = "horizon"
)

// Resumption is where the board's event history stands for a cursor a follower resumes from.
type Resumption struct {
	// History names the board's event history, which every cursor counts in.
	History string
	// Newest is the highest event ID the board ever gave out, the cursor a follower that missed events goes on from.
	Newest int64
	// Whole reports that every event after the cursor can still be read.
	Whole bool
}

// Resumes says whether a follower can resume from the cursor after, counted in history (empty for the board's own). It cannot when GC
// pruned an event after the cursor, when the cursor lies past the newest event the board ever gave out, or when history names the
// history of another database once kept under the same slug.
func (s *Store) Resumes(ctx context.Context, after int64, history string) (Resumption, error) {
	var out Resumption
	var horizon int64
	err := s.read(ctx, func(q sqlitex.Querier) error {
		err := q.QueryRowContext(ctx, `SELECT value FROM board_meta WHERE key = ?`, metaHistory).Scan(&out.History)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return q.QueryRowContext(ctx, `SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM board_meta WHERE key = ?), 0), `+
			`COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'task_events'), 0)`, metaHorizon).Scan(&horizon, &out.Newest)
	})
	if err != nil {
		return Resumption{}, err
	}
	history = strings.TrimSpace(history)
	out.Whole = (history == "" || history == out.History) && after >= horizon && after <= out.Newest
	return out, nil
}

// KindsOf returns kinds trimmed, lowercased, and without repeats, refusing a kind the board never records.
func KindsOf(kinds []string) ([]string, error) {
	var out []string
	for _, kind := range kinds {
		kind = strings.ToLower(strings.TrimSpace(kind))
		switch {
		case kind == "" || slices.Contains(out, kind):
		case !slices.Contains(kanbanconfig.EventKinds, kind):
			return nil, fmt.Errorf("Unknown event kind %s. Known kinds: %s.", kind, strings.Join(kanbanconfig.EventKinds, ", "))
		default:
			out = append(out, kind)
		}
	}
	return out, nil
}

// SQL columns of a task removal matching scanEvent: the deleted event it keeps, with the task's title and assignee.
const removalColumns = "r.event_id, r.task_id, NULL, '" + EventDeleted + "', r.payload, r.created_at, r.title, r.assignee"

// Events returns matching events in ascending ID order along with the next cursor, refusing an unknown event kind. A task deleted from
// the board takes its events with it and leaves one deleted event in their place.
func (s *Store) Events(ctx context.Context, query EventQuery) ([]Event, int64, error) {
	kinds, err := KindsOf(query.Kinds)
	if err != nil {
		return nil, 0, err
	}
	query.Kinds = kinds
	limit := query.Limit
	if limit <= 0 {
		limit = 200
	}
	var where, removed []string
	var args, gone []any
	for _, field := range []struct{ column, removal, value string }{{"e.task_id", "r.task_id", query.Task},
		{"t.assignee", "r.assignee", strings.ToLower(query.Assignee)}, {"t.tenant", "r.tenant", query.Tenant}} {
		if value := strings.TrimSpace(field.value); value != "" {
			where, removed = append(where, field.column+" = ?"), append(removed, field.removal+" = ?")
			args, gone = append(args, value), append(gone, value)
		}
	}
	deletions := len(query.Kinds) == 0 || slices.Contains(query.Kinds, EventDeleted)
	if len(query.Kinds) > 0 {
		where = append(where, "e.kind IN ("+marks(len(query.Kinds))+")")
		for _, kind := range query.Kinds {
			args = append(args, kind)
		}
	}
	var out []Event
	var cursor int64
	err = s.read(ctx, func(q sqlitex.Querier) error {
		var newest int64
		if err := q.QueryRowContext(ctx, `SELECT MAX(COALESCE((SELECT MAX(id) FROM task_events), 0), `+
			`COALESCE((SELECT MAX(event_id) FROM task_removals), 0))`).Scan(&newest); err != nil {
			return err
		}
		cursor = max(newest, query.After)
		bounds := append([]any{query.After, newest}, args...)
		statement := `SELECT ` + eventColumns + ` FROM task_events e JOIN tasks t ON t.id = e.task_id WHERE e.id > ? AND e.id <= ?`
		for _, clause := range where {
			statement += " AND " + clause
		}
		if deletions {
			statement += ` UNION ALL SELECT ` + removalColumns + ` FROM task_removals r WHERE r.event_id > ? AND r.event_id <= ?`
			for _, clause := range removed {
				statement += " AND " + clause
			}
			bounds = append(append(bounds, query.After, newest), gone...)
		}
		// The first column is the event ID, which orders both kinds of row.
		if query.After > 0 || query.Onward {
			statement += ` ORDER BY 1 ASC LIMIT ?`
		} else {
			statement += ` ORDER BY 1 DESC LIMIT ?`
		}
		var err error
		if out, err = rowsOf(ctx, q, scanEvent, statement, append(bounds, limit)...); err != nil {
			return err
		}
		switch {
		case query.After == 0 && !query.Onward:
			slices.Reverse(out)
		case len(out) == limit:
			// Additional events remain for subsequent pages.
			cursor = out[len(out)-1].ID
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, cursor, nil
}

// Counts returns task counts grouped by status, optionally including archived tasks.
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

// Stats summarizes task counts by status and assignee, plus the age of the oldest ready task.
type Stats struct {
	ByStatus    map[string]int
	ByAssignee  map[string]map[string]int
	OldestReady time.Duration
}

// Stats computes non-archived task counts by status and assignee and the oldest ready task age.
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

// Assignee summarizes a known or referenced profile and its task counts by status.
type Assignee struct {
	Name   string
	OnDisk bool
	Counts map[string]int
}

// Assignees returns sorted summaries for all local profiles and any assignees referenced by tasks.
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
