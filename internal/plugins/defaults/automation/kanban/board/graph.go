package board

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/projects"
)

// What a link did: whether the child waits on the parent now
type Linked struct {
	Gated   bool
	Demoted bool
}

// Makes the child wait on the parent, a ready child going back to todo while the parent is not done; run is the run of a worker that links
// its own running task as the child, which may then block on the parent. A link already there is recorded and followed only once
func (s *Store) Link(ctx context.Context, parent, child string, run int64, actor string) (Linked, error) {
	parent, child = strings.TrimSpace(parent), strings.TrimSpace(child)
	if parent == child {
		return Linked{}, errors.New("A task can't wait on itself.")
	}
	var linked Linked
	err := s.write(ctx, func(t *tx) error {
		linked = Linked{}
		above, err := t.task(parent)
		if err != nil && !errors.Is(err, ErrNoTask) {
			return err
		}
		below, err := t.task(child)
		if err != nil && !errors.Is(err, ErrNoTask) {
			return err
		}
		var missing []string
		if above.ID == "" {
			missing = append(missing, parent)
		}
		if below.ID == "" {
			missing = append(missing, child)
		}
		if len(missing) > 0 {
			return fmt.Errorf("There is no task %s on the board. /kanban list shows its tasks.", strings.Join(missing, " or "))
		}
		if below.Status == Running && (run == 0 || below.Run != run) {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s is running, so it can't start waiting on %s now; link them once "+
				"its worker handed it back", child, parent)}
		}
		var loop int
		err = t.QueryRow(`WITH RECURSIVE below(id) AS (SELECT ? UNION SELECT l.child_id FROM task_links l JOIN below b ON l.parent_id = b.id) `+
			`SELECT 1 FROM below WHERE id = ? LIMIT 1`, child, parent).Scan(&loop)
		if err == nil {
			return fmt.Errorf("The task %s already waits on %s, so linking them this way would make a loop.", parent, child)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		added, err := t.Exec(`INSERT OR IGNORE INTO task_links (parent_id, child_id) VALUES (?, ?)`, parent, child)
		if err != nil {
			return err
		}
		fresh, _ := added.RowsAffected()
		if linked.Gated = above.Status != Done && above.Status != Archived; linked.Gated {
			result, err := t.Exec(`UPDATE tasks SET status = ? WHERE id = ? AND status = ?`, Todo, child, Ready)
			if err != nil {
				return err
			}
			if n, _ := result.RowsAffected(); n > 0 {
				linked.Demoted = true
				if err := t.event(child, 0, EventDependency, map[string]any{"reason": "parent_not_done", "demoted": true, "parent": parent}); err != nil {
					return err
				}
			}
		}
		if fresh == 0 {
			return nil
		}
		if err := t.event(child, 0, EventLinked, map[string]any{"parent": parent, "child": child, "actor": actor}); err != nil {
			return err
		}
		return t.inherit(parent, child)
	})
	return linked, err
}

// Lets the child stop waiting on the parent, moving on the tasks nothing holds back now; whether it waited on it
func (s *Store) Unlink(ctx context.Context, parent, child, actor string) (bool, error) {
	parent, child = strings.TrimSpace(parent), strings.TrimSpace(child)
	removed := false
	err := s.write(ctx, func(t *tx) error {
		result, err := t.Exec(`DELETE FROM task_links WHERE parent_id = ? AND child_id = ?`, parent, child)
		if err != nil {
			return err
		}
		n, _ := result.RowsAffected()
		if removed = n > 0; !removed {
			return nil
		}
		if err := t.event(child, 0, EventUnlinked, map[string]any{"parent": parent, "child": child, "actor": actor}); err != nil {
			return err
		}
		_, err = t.recompute(0)
		return err
	})
	return removed, err
}

// Moves todo tasks whose parents are done, and blocked ones the breaker let go, to ready or review; how many, with the failure limit
// of a task that names none
func (s *Store) Recompute(ctx context.Context, limit int) (int, error) {
	var promoted int
	err := s.write(ctx, func(t *tx) error {
		var err error
		promoted, err = t.recompute(limit)
		return err
	})
	return promoted, err
}

// Moves a triage task with its write-up to todo, then on as its parents allow
func (s *Store) Specified(ctx context.Context, id, title, body, actor string) (Landed, error) {
	title = strings.TrimSpace(title)
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status != Triage {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s is %s, not in triage, so it was not written up", id, task.Status)}
		}
		sets, args := []string{"status = ?"}, []any{Todo}
		var changed []string
		if title != "" && title != task.Title {
			sets, args, changed = append(sets, "title = ?"), append(args, title), append(changed, "title")
		}
		if body != "" && body != task.Body {
			sets, args, changed = append(sets, "body = ?"), append(args, body), append(changed, "body")
		}
		result, err := t.Exec(`UPDATE tasks SET `+strings.Join(sets, ", ")+` WHERE id = ? AND status = ?`, append(args, id, Triage)...)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s moved out of triage while it was written up", id)}
		}
		if len(changed) > 0 && strings.TrimSpace(actor) != "" {
			words := "Specified — updated " + strings.Join(changed, ", ") + "; it moves on once its parents are done."
			if _, err := t.comment(id, actor, words); err != nil {
				return err
			}
		}
		payload := map[string]any{"actor": actor}
		if len(changed) > 0 {
			payload["changed_fields"] = changed
		}
		if err := t.event(id, 0, EventSpecified, payload); err != nil {
			return err
		}
		if _, err := t.recompute(0); err != nil {
			return err
		}
		if task, err = t.task(id); err != nil {
			return err
		}
		landed = Landed{Task: id, Status: task.Status}
		return nil
	})
	return landed, err
}

// A split of a triage task: its children with their parents by index, and the profile that owns the task once split
type Plan struct {
	Children []Child
	Owner    string
}

// One task of a split, with the tasks of the split it waits on by their index
type Child struct {
	Title, Body, Assignee string
	Parents               []int
}

// Makes the children of a triage task, which waits on them in todo, each linked to the project the task is of; their ids
func (s *Store) Decomposed(ctx context.Context, id string, plan Plan, promote bool, actor string) ([]string, error) {
	children, err := checked(plan.Children)
	if err != nil {
		return nil, err
	}
	owner := strings.TrimSpace(plan.Owner)
	// The children are linked to the root's project, and those of a root that works in a worktree each get a tree of their own in the
	// project's repository
	project, repo, slug, err := s.childProject(ctx, id)
	if err != nil {
		return nil, err
	}
	var ids []string
	err = s.write(ctx, func(t *tx) error {
		ids = nil
		root, err := t.task(id)
		if err != nil {
			return err
		}
		if root.Status != Triage {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s is %s, not in triage, so it was not split", id, root.Status)}
		}
		var one int
		err = t.QueryRow(`SELECT 1 FROM task_events WHERE task_id = ? AND kind = ? LIMIT 1`, id, EventDecomposed).Scan(&one)
		if err == nil {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s was split already", id)}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		path := root.Workspace.Path
		if root.Workspace.Kind == Worktree {
			path = ""
		}
		by := cmp.Or(strings.TrimSpace(actor), "decomposer")
		made := make([]string, len(children))
		for i, child := range children {
			if made[i], err = t.unused(); err != nil {
				return err
			}
			where, branch := path, ""
			if root.Workspace.Kind == Worktree && repo != "" {
				where, branch = filepath.Join(repo, ".worktrees", made[i]), projects.Branch(slug, made[i], child.Title)
			}
			if _, err := t.Exec(`INSERT INTO tasks (id, title, body, assignee, status, created_by, created_at, workspace_kind, workspace_path, `+
				`branch, tenant, effort, session, project) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, made[i], child.Title, child.Body,
				child.Assignee, Todo, by, epoch(t.now), root.Workspace.Kind, where, branch, root.Tenant, root.Effort, root.Session,
				project); err != nil {
				return err
			}
			created := map[string]any{"by": by, "from_decompose_of": id}
			if project != "" {
				created["project"] = project
			}
			if err := t.event(made[i], 0, EventCreated, created); err != nil {
				return err
			}
			if err := t.inherit(id, made[i]); err != nil {
				return err
			}
		}
		for i, child := range children {
			for _, parent := range child.Parents {
				if _, err := t.Exec(`INSERT OR IGNORE INTO task_links (parent_id, child_id) VALUES (?, ?)`, made[parent], made[i]); err != nil {
					return err
				}
				if err := t.event(made[i], 0, EventLinked, map[string]any{"parent": made[parent], "child": made[i]}); err != nil {
					return err
				}
			}
			if _, err := t.Exec(`INSERT OR IGNORE INTO task_links (parent_id, child_id) VALUES (?, ?)`, made[i], id); err != nil {
				return err
			}
		}
		query, args := `UPDATE tasks SET status = ? WHERE id = ? AND status = ?`, []any{Todo, id, Triage}
		if owner != "" {
			query, args = `UPDATE tasks SET status = ?, assignee = ? WHERE id = ? AND status = ?`, []any{Todo, owner, id, Triage}
		}
		result, err := t.Exec(query, args...)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s moved out of triage while it was split", id)}
		}
		if strings.TrimSpace(actor) != "" {
			if _, err := t.comment(id, actor, "Decomposed into "+strings.Join(made, ", ")+". Root will wake when all children complete."); err != nil {
				return err
			}
		}
		payload := map[string]any{"child_ids": made, "root_assignee": owner, "actor": actor}
		if owner == "" {
			payload["root_assignee"] = nil
		}
		if err := t.event(id, 0, EventDecomposed, payload); err != nil {
			return err
		}
		if promote {
			if _, err := t.recompute(0); err != nil {
				return err
			}
		}
		ids = made
		return nil
	})
	return ids, err
}

// The children of a split trimmed and checked: each with a title, waiting only on other tasks of the split, each of them once, and never on
// each other in a loop
func checked(children []Child) ([]Child, error) {
	if len(children) == 0 {
		return nil, errors.New("A split needs at least one task.")
	}
	out := make([]Child, len(children))
	next := make([][]int, len(children))
	waits := make([]int, len(children))
	for i, child := range children {
		child.Title, child.Assignee = strings.TrimSpace(child.Title), strings.ToLower(strings.TrimSpace(child.Assignee))
		if child.Title == "" {
			return nil, fmt.Errorf("Task %d of the split has no title.", i+1)
		}
		var parents []int
		for _, parent := range child.Parents {
			if parent < 0 || parent >= len(children) || parent == i {
				return nil, fmt.Errorf("Task %d of the split waits on task %d, which is not another task of the split.", i+1, parent+1)
			}
			if !slices.Contains(parents, parent) {
				parents = append(parents, parent)
				next[parent] = append(next[parent], i)
				waits[i]++
			}
		}
		child.Parents = parents
		out[i] = child
	}
	var free []int
	for i, n := range waits {
		if n == 0 {
			free = append(free, i)
		}
	}
	seen := 0
	for len(free) > 0 {
		node := free[len(free)-1]
		free = free[:len(free)-1]
		seen++
		for _, after := range next[node] {
			if waits[after]--; waits[after] == 0 {
				free = append(free, after)
			}
		}
	}
	if seen != len(children) {
		return nil, errors.New("The tasks of the split wait on each other in a loop, so none of them could start.")
	}
	return out, nil
}

// Moves the todo tasks whose parents are done or archived, and the blocked ones the breaker let go once their failures fell below the
// limit, to where they go back to; how many. A limit of zero or less is the shared setting's
func (t *tx) recompute(limit int) (int, error) {
	if limit <= 0 {
		limit = t.store.failureLimit()
	}
	type candidate struct {
		id, status        string
		failures, retries int
	}
	rows, err := t.Query(`SELECT id, status, failures, max_retries FROM tasks WHERE status IN (?, ?) ORDER BY priority DESC, created_at, id`,
		Todo, Blocked)
	if err != nil {
		return 0, err
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.status, &c.failures, &c.retries); err != nil {
			rows.Close()
			return 0, err
		}
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	promoted := 0
	for _, c := range candidates {
		if c.status == Blocked {
			if c.failures >= cmp.Or(c.retries, limit) {
				continue
			}
			sticky, err := t.sticky(c.id)
			if err != nil {
				return promoted, err
			}
			if sticky {
				continue
			}
		}
		open, err := t.open(c.id)
		if err != nil {
			return promoted, err
		}
		if len(open) > 0 {
			continue
		}
		to, err := t.resume(c.id)
		if err != nil {
			return promoted, err
		}
		result, err := t.Exec(`UPDATE tasks SET status = ? WHERE id = ? AND status = ?`, to, c.id, c.status)
		if err != nil {
			return promoted, err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			continue
		}
		var payload map[string]any
		if to != Ready {
			payload = map[string]any{"status": to}
		}
		if err := t.event(c.id, 0, EventPromoted, payload); err != nil {
			return promoted, err
		}
		promoted++
	}
	return promoted, nil
}

// Parents of the task that are not done nor archived, by id
func (t *tx) open(task string) ([]Task, error) {
	rows, err := t.Query(`SELECT `+taskColumns+` FROM tasks WHERE id IN (SELECT parent_id FROM task_links WHERE child_id = ?) `+
		`AND status NOT IN (?, ?) ORDER BY id`, task, Done, Archived)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var open []Task
	for rows.Next() {
		parent, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		open = append(open, parent)
	}
	return open, rows.Err()
}

// Kinds of event that say where a task goes back to once it is let go of
var lifecycle = []string{EventBlocked, EventBlockLoop, EventDependency, EventGaveUp, EventUnblocked, EventChanges, EventReviewReopened,
	EventStatus, EventReclaimed, EventStale, EventTimedOut, EventCrashed, EventViolation, EventSpawnFailed, EventRateLimited, EventInterrupted,
	EventScheduled, EventReconciled}

// Where a task let go of goes back to: review when the newest event that says so carries review as the status it resumes, retries or came
// from, else ready
func (t *tx) resume(task string) (string, error) {
	args := []any{task}
	for _, kind := range lifecycle {
		args = append(args, kind)
	}
	var text string
	err := t.QueryRow(`SELECT payload FROM task_events WHERE task_id = ? AND kind IN (`+marks(len(lifecycle))+`) ORDER BY id DESC LIMIT 1`,
		args...).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return Ready, nil
	}
	if err != nil {
		return "", err
	}
	payload := jsonMap(text)
	for _, key := range []string{"resume_status", "retry_status", "source_status"} {
		if payload[key] == Review {
			return Review, nil
		}
	}
	return Ready, nil
}

// Whether the block of a blocked task waits for a person: the newest event that blocked it is a block a worker or a person asked, or a
// trip of the breaker for good; a trip the breaker lets go of once the failures fall below the limit is not
func (t *tx) sticky(task string) (bool, error) {
	var kind, text string
	err := t.QueryRow(`SELECT kind, payload FROM task_events WHERE task_id = ? AND kind IN (?, ?) ORDER BY id DESC LIMIT 1`, task,
		EventBlocked, EventGaveUp).Scan(&kind, &text)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if kind == EventBlocked {
		return true, nil
	}
	sticky, _ := jsonMap(text)["sticky"].(bool)
	return sticky, nil
}
