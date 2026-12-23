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
	"time"

	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Landed describes the resulting task status and run after a state transition.
type Landed struct {
	Task   string
	Run    int64
	Status string
	// Recorded block kind and originally requested kind if overridden.
	Kind, Asked string
	// Optional informational note explaining the transition.
	Note string
}

// Refusal describes a rejected board operation that left the task unchanged.
type Refusal struct {
	Kind    string
	Message string
	// Unverified card IDs rejected during completion.
	Cards []string
}

func (r *Refusal) Error() string { return r.Message }

// Refusal reason categories.
const (
	RefusedPhantom    = "phantom"
	RefusedEvidence   = "evidence"
	RefusedArtifacts  = "artifacts"
	RefusedParents    = "parents"
	RefusedLive       = "live"
	RefusedAcceptance = "acceptance"
	RefusedGate       = "gate"
	RefusedState      = "state"
	RefusedReviewer   = "reviewer"
)

// Spec defines parameters for creating a new task.
type Spec struct {
	Title, Body, Assignee   string
	Parents                 []string
	Workspace               Workspace
	Tenant                  string
	Priority                int
	Triage                  bool
	Key                     string
	MaxRuntime              time.Duration
	MaxRetries              int
	Skills                  []string
	Model, Provider, Effort string
	Goal                    bool
	GoalTurns               int
	Contract                string
	// Create the task in blocked status waiting for manual unblock.
	Blocked bool
	// Originating session and parent creator task ID for subscription inheritance.
	Session, Creator string
	CreatedBy        string
	Role             string
	// Project ID, slug, or name. Empty takes the creator's project, else the board's.
	Project string
	// Omit project inheritance from creator or board.
	Unlinked bool
	// Extra writable folders granted to the worker beyond its workspace.
	Writable []string
	// Chat sender creating the task (zero when local, client, or icebath) and their optional guard reason (tools.GuardOf).
	// The worker runs under this author.
	By    tools.Author
	Guard string
	// Resolved project repository and branch slug populated by projectFor.
	repo, slug string
}

// Created holds the newly created or deduplicated task and any blocking parent ID.
type Created struct {
	Task     Task
	Existing bool
	Gated    string
}

// Create inserts a new task (or returns an existing active task matching Key) and links dependencies and subscriptions.
func (s *Store) Create(ctx context.Context, spec Spec) (Created, error) {
	linked, err := s.projectFor(ctx, spec)
	if err != nil {
		// Preserve idempotency even if the task's project was archived or deleted since creation.
		if existing, ok := s.keyed(ctx, spec.Key); ok {
			return Created{Task: existing, Existing: true}, nil
		}
		return Created{}, err
	}
	var created Created
	err = s.write(ctx, func(t *tx) error {
		var err error
		created, err = t.create(linked)
		return err
	})
	return created, err
}

// keyed looks up the newest non-archived task matching idempotency key.
func (s *Store) keyed(ctx context.Context, key string) (Task, bool) {
	if key = strings.TrimSpace(key); key == "" {
		return Task{}, false
	}
	var task Task
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		task, err = scanTask(q.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE idempotency_key = ? AND status != ? `+
			`ORDER BY created_at DESC, id DESC LIMIT 1`, key, Archived))
		return err
	})
	return task, err == nil
}

// Edit specifies task fields to update. A nil field is left unchanged.
type Edit struct {
	Title, Body *string
	Priority    *int
	Result      *string
	Summary     *string
	Metadata    map[string]any
	// Replaces the task's writable folders.
	Writable *[]string
	// Chat sender making the edit (zero when local or from a client) and optional guard reason. Editing title or body transfers
	// task attribution to By. Local updates to writable folders clear the guard so the worker receives them.
	By    tools.Author
	Guard string
}

// Edit updates task fields and optionally rewrites completion result/summary/metadata on done tasks.
func (s *Store) Edit(ctx context.Context, id string, edit Edit, actor string) (Landed, error) {
	switch {
	case edit.Title == nil && edit.Body == nil && edit.Priority == nil && edit.Result == nil && edit.Writable == nil:
		return Landed{}, errors.New("Nothing to update: provide title, body, priority, result, or writable folders.")
	case edit.Title != nil && strings.TrimSpace(*edit.Title) == "":
		return Landed{}, errors.New("Task title cannot be empty.")
	case edit.Result == nil && (edit.Summary != nil || edit.Metadata != nil):
		return Landed{}, errors.New("Summary and metadata require a result update.")
	}
	if edit.Result != nil {
		result := strings.TrimSpace(redact.Text("", *edit.Result, redact.Mode{Force: true, Read: true, Secret: true}))
		edit.Result = &result
	}
	if edit.Summary != nil {
		summary := strings.TrimSpace(redact.Text("", *edit.Summary, redact.Mode{Force: true, Read: true, Secret: true}))
		edit.Summary = &summary
	}
	if edit.Metadata != nil {
		edit.Metadata = scrubbed(edit.Metadata)
	}
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if edit.Result != nil && task.Status != Done {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s is %s, and a result can only be edited on a done task", id,
				task.Status)}
		}
		var sets, fields, changed []string
		var args []any
		if edit.Title != nil {
			sets, args, fields = append(sets, "title = ?"), append(args, strings.TrimSpace(*edit.Title)), append(fields, "title")
		}
		if edit.Body != nil {
			sets, args, fields = append(sets, "body = ?"), append(args, *edit.Body), append(fields, "body")
		}
		changed = append(changed, fields...)
		if edit.Priority != nil {
			sets, args, changed = append(sets, "priority = ?"), append(args, *edit.Priority), append(changed, "priority")
		}
		if edit.Result != nil {
			sets, args, changed = append(sets, "result = ?"), append(args, *edit.Result), append(changed, "result")
		}
		if edit.Writable != nil {
			sets, args, changed = append(sets, "writable = ?"), append(args, jsonText(*edit.Writable)), append(changed, "writable")
		}
		// The local user setting a task's writable folders grants them to it, whoever wrote it.
		if edit.Writable != nil && edit.By == (tools.Author{}) {
			sets = append(sets, "guard = ''")
		}
		// A chat sender who rewrites the task takes it over, and a guard on either of them stays: the worker still reads what the
		// earlier one wrote in the comments, so only the local user's own folders edit lifts a guard.
		if (edit.Title != nil || edit.Body != nil) && edit.By != (tools.Author{}) {
			sets = append(sets, "author = ?", "guard = CASE WHEN ? != '' THEN ? ELSE guard END")
			args = append(args, authorText(edit.By), strings.TrimSpace(edit.Guard), strings.TrimSpace(edit.Guard))
		}
		result, err := t.Exec(`UPDATE tasks SET `+strings.Join(sets, ", ")+` WHERE id = ? AND status = ?`, append(args, id, task.Status)...)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s changed concurrently during edit. Read it again and retry", id)}
		}
		if edit.Priority != nil {
			if err := t.event(id, 0, EventReprioritized, map[string]any{"priority": *edit.Priority, "actor": actor}); err != nil {
				return err
			}
		}
		if edit.Writable != nil {
			fields = append(fields, "writable")
		}
		if len(fields) > 0 {
			if err := t.event(id, 0, EventEdited, map[string]any{"fields": fields, "actor": actor}); err != nil {
				return err
			}
		}
		if edit.Result != nil {
			run, err := t.rewrite(task, *edit.Result, edit.Summary, edit.Metadata)
			if err != nil {
				return err
			}
			summary := *edit.Result
			if edit.Summary != nil {
				summary = *edit.Summary
			}
			fields := []string{"result", "summary"}
			if edit.Metadata != nil {
				fields = append(fields, "metadata")
			}
			changed = append(changed, fields[1:]...)
			if err := t.event(id, run, EventEdited, map[string]any{"fields": fields, "result_len": len([]rune(*edit.Result)),
				"summary": strs.Nullable(strings.TrimSpace(summary)), "actor": actor}); err != nil {
				return err
			}
		}
		t.fire(task.Assignee, id, hooks.BoardTaskUpdated{Board: t.about(task), Assignee: task.Assignee, Run: task.Run, Changed: changed})
		landed = Landed{Task: id, Run: task.Run, Status: task.Status}
		return nil
	})
	return landed, err
}

// Assign updates a task's assignee profile. A non-empty source guards automated default assignments against manual overrides.
func (s *Store) Assign(ctx context.Context, id, profile, actor, source string) (Landed, error) {
	profile = strings.ToLower(strings.TrimSpace(profile))
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status == Running {
			return &Refusal{Kind: RefusedLive, Message: fmt.Sprintf("task %s has an active worker (%s). Wait for it to finish or run "+
				"/kanban reclaim %s first", id, task.Assignee, id)}
		}
		if source != "" && task.Assignee != "" && task.Assignee != profile {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s was already assigned to %s", id, task.Assignee)}
		}
		query := `UPDATE tasks SET assignee = ? WHERE id = ? AND status = ?`
		if profile != task.Assignee {
			query = `UPDATE tasks SET assignee = ?, failures = 0, last_failure = '' WHERE id = ? AND status = ?`
		}
		result, err := t.Exec(query, profile, id, task.Status)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s changed concurrently while assigning to %s. Read it again and "+
				"retry", id, cmp.Or(profile, "unassigned"))}
		}
		payload := map[string]any{"assignee": profile, "from": task.Assignee, "actor": actor}
		if source != "" {
			payload["source"] = source
		}
		if err := t.event(id, 0, EventAssigned, payload); err != nil {
			return err
		}
		if profile != task.Assignee {
			task.Assignee = profile
			t.fire(profile, id, hooks.BoardTaskUpdated{Board: t.about(task), Assignee: profile, Run: task.Run, Changed: []string{"assignee"}})
		}
		landed = Landed{Task: id, Status: task.Status}
		return nil
	})
	return landed, err
}

// SetModel sets per-task model, provider, and reasoning effort overrides. An empty value clears its override to the profile default.
func (s *Store) SetModel(ctx context.Context, id, model, provider, effort, actor string) (Landed, error) {
	model, provider, effort = strings.TrimSpace(model), strings.TrimSpace(provider), strings.ToLower(strings.TrimSpace(effort))
	if provider != "" && model == "" {
		return Landed{}, errors.New("A provider needs a model. Specify the model as well.")
	}
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status == Archived {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s is archived. Run /kanban reopen %s before setting its model",
				id, id)}
		}
		result, err := t.Exec(`UPDATE tasks SET model = ?, provider = ?, effort = ? WHERE id = ? AND status = ?`, model, provider, effort, id,
			task.Status)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s changed concurrently while setting model. Read it again and retry",
				id)}
		}
		if err := t.event(id, 0, EventModel, map[string]any{"model": model, "provider": provider, "effort": effort, "actor": actor}); err != nil {
			return err
		}
		var changed []string
		for field, values := range map[string][2]string{"model": {task.Model, model}, "provider": {task.Provider, provider},
			"effort": {task.Effort, effort}} {
			if values[0] != values[1] {
				changed = append(changed, field)
			}
		}
		if len(changed) > 0 {
			slices.Sort(changed)
			t.fire(task.Assignee, id, hooks.BoardTaskUpdated{Board: t.about(task), Assignee: task.Assignee, Run: task.Run, Changed: changed})
		}
		landed = Landed{Task: id, Run: task.Run, Status: task.Status}
		return nil
	})
	return landed, err
}

// Rehome updates a task's workspace kind, path, and branch for future runs.
func (s *Store) Rehome(ctx context.Context, id string, workspace Workspace, actor string) (Landed, error) {
	task, err := s.Task(ctx, id)
	if err != nil {
		return Landed{}, err
	}
	if refusal := rehomable(task); refusal != nil {
		return Landed{}, refusal
	}
	spec := Spec{Title: task.Title, Assignee: task.Assignee, Workspace: workspace, Contract: task.Contract, Unlinked: true}
	// Keep active project inheritance if available, else treat the task as unlinked.
	if task.Project != "" {
		if place, ok, err := s.boards.placed(task.Project); err == nil && ok && !place.Archived {
			spec.Project, spec.Unlinked = place.ID, false
		}
	}
	if spec, err = s.projectFor(ctx, spec); err != nil {
		return Landed{}, err
	}
	if spec, err = s.shape(spec); err != nil {
		return Landed{}, err
	}
	pointed := spec.Workspace
	if spec.repo != "" {
		pointed.Path = filepath.Join(spec.repo, ".worktrees", task.ID)
	}
	if spec.slug != "" {
		pointed.Branch = projects.Branch(spec.slug, task.ID, task.Title)
	}
	var landed Landed
	err = s.write(ctx, func(t *tx) error {
		landed = Landed{}
		now, err := t.task(id)
		if err != nil {
			return err
		}
		if refusal := rehomable(now); refusal != nil {
			return refusal
		}
		landed = Landed{Task: id, Status: now.Status}
		if now.Workspace == pointed {
			return nil
		}
		result, err := t.Exec(`UPDATE tasks SET workspace_kind = ?, workspace_path = ?, branch = ? WHERE id = ? AND status = ? `+
			`AND current_run IS NULL`, pointed.Kind, pointed.Path, pointed.Branch, id, now.Status)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(now, 0, "set workspace")
		}
		if err := t.event(id, 0, EventRehomed, map[string]any{"workspace_kind": pointed.Kind, "workspace_path": pointed.Path,
			"branch": pointed.Branch, "previous_kind": now.Workspace.Kind, "previous_path": now.Workspace.Path, "actor": actor}); err != nil {
			return err
		}
		t.fire(now.Assignee, id, hooks.BoardTaskUpdated{Board: t.about(now), Assignee: now.Assignee, Run: now.Run,
			Changed: []string{"workspace"}})
		if before := strings.TrimSpace(now.Workspace.Path); before != "" && before != pointed.Path && fsx.IsDir(fsx.ExpandHome(before)) {
			landed.Note = fmt.Sprintf("Previous directory %s was left untouched.", before)
		}
		return nil
	})
	return landed, err
}

// rehomable rejects workspace changes on running, done, or archived tasks.
func rehomable(task Task) *Refusal {
	switch task.Status {
	case Running:
		return &Refusal{Kind: RefusedLive, Message: fmt.Sprintf("task %s has an active worker in its workspace. Stop it first with "+
			"/kanban reclaim %s", task.ID, task.ID)}
	case Done, Archived:
		return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s is %s and no longer uses a workspace. Run /kanban reopen %s first",
			task.ID, task.Status, task.ID)}
	}
	return nil
}

// Comment posts a comment on task, attributing the active run if called from the task's own worker turn. A chat sender commenting
// on an unattributed task claims attribution because the worker reads the comment, and any guarded sender marks the task guarded
// so the worker will not skip approval for writable folders.
func (s *Store) Comment(ctx context.Context, id, author string, by tools.Author, guard, body string) (int64, error) {
	run := int64(0)
	if attempt, ok := AttemptOf(ctx); ok && attempt.Board == s.Slug() && attempt.Task == id {
		run = attempt.Run
	}
	var comment int64
	err := s.write(ctx, func(t *tx) error {
		var err error
		if comment, err = t.commented(id, author, body, run); err != nil || by == (tools.Author{}) {
			return err
		}
		_, err = t.Exec(`UPDATE tasks SET author = CASE WHEN author = '' THEN ? ELSE author END, guard = CASE WHEN guard = '' THEN ? ELSE `+
			`guard END WHERE id = ?`, authorText(by), strings.TrimSpace(guard), id)
		return err
	})
	return comment, err
}

// create inserts the task, dependency links, events, and inherited subscriptions within tx.
func (t *tx) create(spec Spec) (Created, error) {
	spec, err := t.store.shape(spec)
	if err != nil {
		return Created{}, err
	}
	if spec.Key != "" {
		existing, err := scanTask(t.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE idempotency_key = ? AND status != ? `+
			`ORDER BY created_at DESC, id DESC LIMIT 1`, spec.Key, Archived))
		if err == nil {
			return Created{Task: existing, Existing: true}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Created{}, err
		}
	}
	tenant := spec.Tenant
	var missing []string
	var open []Task
	for _, id := range spec.Parents {
		parent, err := t.task(id)
		if errors.Is(err, ErrNoTask) {
			missing = append(missing, id)
			continue
		}
		if err != nil {
			return Created{}, err
		}
		tenant = cmp.Or(tenant, parent.Tenant)
		if parent.Status != Done && parent.Status != Archived {
			open = append(open, parent)
		}
	}
	if len(missing) > 0 {
		return Created{}, fmt.Errorf("Parent task %s not found on the board. Run /kanban list to view tasks.",
			strings.Join(missing, ", "))
	}
	var creator Task
	if spec.Creator != "" {
		found, err := t.task(spec.Creator)
		if err != nil && !errors.Is(err, ErrNoTask) {
			return Created{}, err
		}
		if err == nil {
			creator = found
		}
	}
	status := Ready
	switch {
	case spec.Blocked:
		status = Blocked
	case spec.Triage:
		status = Triage
	case len(open) > 0:
		status = Todo
	}
	id, err := t.unused()
	if err != nil {
		return Created{}, err
	}
	// Derive project worktree path and branch name from the generated task ID.
	if spec.repo != "" {
		spec.Workspace.Path = filepath.Join(spec.repo, ".worktrees", id)
	}
	if spec.slug != "" {
		spec.Workspace.Branch = projects.Branch(spec.slug, id, spec.Title)
	}
	session := cmp.Or(spec.Session, creator.Session)
	if _, err := t.Exec(`INSERT INTO tasks (id, title, body, assignee, status, priority, created_by, created_at, workspace_kind, `+
		`workspace_path, branch, tenant, idempotency_key, max_runtime, max_retries, skills, model, provider, effort, goal, goal_turns, `+
		`session, contract, role, project, writable, author, guard) VALUES (`+marks(28)+`)`, id, spec.Title, spec.Body, spec.Assignee,
		status, spec.Priority, spec.CreatedBy, epoch(t.now), spec.Workspace.Kind, spec.Workspace.Path, spec.Workspace.Branch, tenant,
		spec.Key, int64(spec.MaxRuntime/time.Second), spec.MaxRetries, jsonText(spec.Skills), spec.Model, spec.Provider, spec.Effort,
		spec.Goal, spec.GoalTurns, session, spec.Contract, spec.Role, spec.Project, jsonText(spec.Writable), authorText(spec.By),
		guarded(spec.By, spec.Guard)); err != nil {
		return Created{}, err
	}
	for _, parent := range spec.Parents {
		if _, err := t.Exec(`INSERT OR IGNORE INTO task_links (parent_id, child_id) VALUES (?, ?)`, parent, id); err != nil {
			return Created{}, err
		}
	}
	payload := map[string]any{"assignee": spec.Assignee, "status": status, "parents": spec.Parents, "tenant": tenant,
		"workspace_kind": spec.Workspace.Kind, "workspace_path": spec.Workspace.Path, "created_by": spec.CreatedBy}
	for key, value := range map[string]string{"creator_task_id": creator.ID, "branch": spec.Workspace.Branch, "model": spec.Model,
		"provider": spec.Provider, "effort": spec.Effort, "role": spec.Role, "contract": spec.Contract, "project": spec.Project} {
		if value != "" {
			payload[key] = value
		}
	}
	if len(spec.Skills) > 0 {
		payload["skills"] = spec.Skills
	}
	if spec.Goal {
		payload["goal"] = true
	}
	if err := t.event(id, 0, EventCreated, payload); err != nil {
		return Created{}, err
	}
	switch status {
	case Blocked:
		err = t.event(id, 0, EventBlocked, map[string]any{"reason": "initial_status", "status": Blocked, "actor": cmp.Or(spec.CreatedBy, "user")})
	case Todo:
		err = t.event(id, 0, EventDependency, map[string]any{"reason": "parent_not_done", "parent": open[0].ID})
	}
	if err != nil {
		return Created{}, err
	}
	for _, parent := range spec.Parents {
		if err := t.inherit(parent, id); err != nil {
			return Created{}, err
		}
	}
	if creator.ID != "" {
		if err := t.inherit(creator.ID, id); err != nil {
			return Created{}, err
		}
	}
	task, err := t.task(id)
	if err != nil {
		return Created{}, err
	}
	created := Created{Task: task}
	if len(open) > 0 {
		created.Gated = open[0].ID
	}
	return created, nil
}

// guarded returns the trimmed guard string for chat authors, or "" for local users who are never guarded.
func guarded(by tools.Author, guard string) string {
	if by == (tools.Author{}) {
		return ""
	}
	return strings.TrimSpace(guard)
}

// shape normalizes and validates spec fields, workspace defaults, and contract format.
func (s *Store) shape(spec Spec) (Spec, error) {
	spec.Title = strings.TrimSpace(spec.Title)
	// Normalize assignee profile names to lowercase.
	spec.Assignee = strings.ToLower(strings.TrimSpace(spec.Assignee))
	spec.Tenant, spec.Key = strings.TrimSpace(spec.Tenant), strings.TrimSpace(spec.Key)
	spec.Model, spec.Provider = strings.TrimSpace(spec.Model), strings.TrimSpace(spec.Provider)
	spec.Effort = strings.ToLower(strings.TrimSpace(spec.Effort))
	spec.Session, spec.Creator = strings.TrimSpace(spec.Session), strings.TrimSpace(spec.Creator)
	spec.CreatedBy = strings.TrimSpace(spec.CreatedBy)
	workspace := Workspace{Kind: cmp.Or(strings.TrimSpace(spec.Workspace.Kind), Scratch), Path: strings.TrimSpace(spec.Workspace.Path),
		Branch: strings.TrimSpace(spec.Workspace.Branch)}
	switch {
	case spec.Title == "":
		return Spec{}, errors.New("Task title cannot be empty.")
	case workspace.Kind != Scratch && workspace.Kind != Dir && workspace.Kind != Worktree:
		return Spec{}, fmt.Errorf("Workspace kind must be scratch, dir, or worktree, got %s.", workspace.Kind)
	case workspace.Branch != "" && workspace.Kind != Worktree:
		return Spec{}, errors.New("Branch requires a worktree workspace.")
	case workspace.Branch != "" && !git.BranchName(workspace.Branch):
		return Spec{}, fmt.Errorf("%q is not a valid git branch name (cannot contain spaces, control characters, '..', '@{', "+
			"'~^:?*[\\', leading '-', trailing '.', leading/trailing or doubled '/', '@', 'HEAD', or segments starting with '.' or "+
			"ending with '.lock').", workspace.Branch)
	case spec.Provider != "" && spec.Model == "":
		return Spec{}, errors.New("A provider needs a model. Specify the model as well.")
	case spec.MaxRuntime < 0 || spec.MaxRetries < 0 || spec.GoalTurns < 0:
		return Spec{}, errors.New("Task limits cannot be negative.")
	}
	if workspace.Path != "" {
		workspace.Path = filepath.Clean(fsx.ExpandHome(workspace.Path))
		if !filepath.IsAbs(workspace.Path) {
			return Spec{}, fmt.Errorf("Workspace folder must be an absolute path such as ~/projects/site, got %s.", spec.Workspace.Path)
		}
	}
	if workspace.Path == "" && workspace.Kind == Dir {
		board, err := s.boards.Board(s.Slug())
		if err != nil {
			return Spec{}, err
		}
		if workspace.Path = board.Workdir; workspace.Path == "" {
			return Spec{}, fmt.Errorf("A dir workspace requires a folder path or a board default workdir (/kanban boards workdir %s <path>).",
				s.Slug())
		}
	}
	spec.Workspace = workspace
	contract, err := Contract(spec.Contract)
	if err != nil {
		return Spec{}, err
	}
	spec.Contract = contract
	spec.Parents, spec.Skills = trimmed(spec.Parents), trimmed(spec.Skills)
	return spec, nil
}

// unused generates a unique task ID within tx.
func (t *tx) unused() (string, error) {
	for {
		id := NewID()
		var one int
		err := t.QueryRow(`SELECT 1 FROM tasks WHERE id = ?`, id).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return id, nil
		}
		if err != nil {
			return "", err
		}
	}
}

// rewrite updates the summary and optional metadata of the latest completed run, or inserts a synthetic run.
func (t *tx) rewrite(task Task, result string, summary *string, metadata map[string]any) (int64, error) {
	text := result
	if summary != nil {
		text = *summary
	}
	var run int64
	err := t.QueryRow(`SELECT id FROM task_runs WHERE task_id = ? AND outcome = ? ORDER BY COALESCE(ended_at, started_at) DESC, id DESC LIMIT 1`,
		task.ID, OutcomeCompleted).Scan(&run)
	if errors.Is(err, sql.ErrNoRows) {
		return t.synthesize(task, Ready, OutcomeCompleted, text, metadata)
	}
	if err != nil {
		return 0, err
	}
	if _, err := t.Exec(`UPDATE task_runs SET summary = ? WHERE id = ?`, text, run); err != nil {
		return 0, err
	}
	if metadata != nil {
		if _, err := t.Exec(`UPDATE task_runs SET metadata = ? WHERE id = ?`, jsonText(metadata), run); err != nil {
			return 0, err
		}
	}
	return run, nil
}

// end closes an open run with terminal fields, returning whether an open run was updated.
func (t *tx) end(run int64, outcome, summary, failure string, metadata map[string]any) (bool, error) {
	if run == 0 {
		return false, nil
	}
	result, err := t.Exec(`UPDATE task_runs SET outcome = ?, summary = ?, error = ?, metadata = ?, ended_at = ? WHERE id = ? `+
		`AND ended_at IS NULL`, outcome, summary, failure, jsonText(metadata), epoch(t.now), run)
	if err != nil {
		return false, err
	}
	n, _ := result.RowsAffected()
	return n > 0, nil
}

// synthesize records a completed synthetic run for transitions without an active worker run.
func (t *tx) synthesize(task Task, lane, outcome, summary string, metadata map[string]any) (int64, error) {
	result, err := t.Exec(`INSERT INTO task_runs (task_id, profile, lane, claim, max_runtime, started_at, ended_at, outcome, summary, `+
		`metadata) VALUES (?, ?, ?, '', ?, ?, ?, ?, ?, ?)`, task.ID, task.Assignee, lane, int64(task.MaxRuntime/time.Second), epoch(t.now),
		epoch(t.now), outcome, summary, jsonText(metadata))
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

// about builds the hook metadata payload for task.
func (t *tx) about(task Task) hooks.Board {
	return hooks.Board{Board: t.store.Slug(), Task: task.ID, Profile: t.store.settings(task.Assignee).Profile()}
}

// failureLimit returns the global consecutive failure threshold.
func (s *Store) failureLimit() int {
	return max(s.settings("").GetInt(kanbanconfig.FailureLimit), 1)
}

// busy returns RefusedLive if a live worker owns task and neither run nor force overrides it.
func (s *Store) busy(task Task, run int64, force bool) error {
	if run != 0 || force || task.Status != Running || !s.Alive(task.ID) {
		return nil
	}
	return &Refusal{Kind: RefusedLive, Message: fmt.Sprintf("task %s has an active worker. Wait for it to finish or run /kanban reclaim %s",
		task.ID, task.ID)}
}

// moved returns RefusedState when the task status or open run ID no longer permits what.
func moved(task Task, run int64, what string) *Refusal {
	if run != 0 && task.Run != run {
		return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("run %d is no longer open for task %s (status %s), cannot %s",
			run, task.ID, task.Status, what)}
	}
	return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s is %s, cannot %s", task.ID, task.Status, what)}
}

// waiting returns RefusedParents listing incomplete parent tasks.
func waiting(task string, open []Task) *Refusal {
	parts := make([]string, len(open))
	for i, parent := range open {
		parts[i] = parent.ID + " (" + parent.Status + ")"
	}
	return &Refusal{Kind: RefusedParents, Message: fmt.Sprintf("unsatisfied parent dependencies: %s. Complete the parents first, or "+
		"/kanban unlink <parent> %s", strings.Join(parts, ", "), task)}
}

// orNull converts a zero run ID to nil for SQL NULL.
func orNull(run int64) any {
	if run == 0 {
		return nil
	}
	return run
}

// trimmed deduplicates and trims non-empty strings in order, never returning nil.
func trimmed(words []string) []string {
	out := []string{}
	for _, word := range words {
		if word = strings.TrimSpace(word); word != "" && !slices.Contains(out, word) {
			out = append(out, word)
		}
	}
	return out
}
