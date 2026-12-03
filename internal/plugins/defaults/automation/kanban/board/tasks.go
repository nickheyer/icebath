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

	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Where a change left the task
type Landed struct {
	Task   string
	Run    int64
	Status string
	// Kind a block was recorded as, and the one asked for when it was recorded as another
	Kind, Asked string
	// What a person or a worker is told more of how it landed, empty for nothing
	Note string
}

// What the board refused of a change, the task left as it was
type Refusal struct {
	Kind    string
	Message string
	// Ids of the created cards that are not the worker's
	Cards []string
}

func (r *Refusal) Error() string { return r.Message }

// Kinds of refusal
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

// What a new task is made of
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
	// Starts blocked, for work that waits on a person first
	Blocked bool
	// Session it is made from, and the task of the worker that makes it, whose session and follows it takes
	Session, Creator string
	CreatedBy        string
	Role             string
	// Project to link it to, by its id, slug or name; the one of the worker's task that makes it, else the board's, when empty
	Project string
	// Linked to no project, the worker's and the board's left out
	Unlinked bool
	// Writable lists the folders its worker changes without asking, besides the session's folder.
	Writable []string
	// Repository the worktree of a task of a project is made under .worktrees of, and the slug its branch starts with, once its id is
	// drawn; set as the project is found
	repo, slug string
}

// What a create made: the task, whether the key found one made before, and the first open parent it waits on
type Created struct {
	Task     Task
	Existing bool
	Gated    string
}

// Makes the task of the spec in triage, blocked, in todo while a parent is open, else ready; it follows what its parents and the worker
// that makes it follow, and is linked to the project it names, its worker's or its board's. A key a task not archived holds gives that task
// back rather than a second one
func (s *Store) Create(ctx context.Context, spec Spec) (Created, error) {
	linked, err := s.projectFor(ctx, spec)
	if err != nil {
		// A key a task holds gives that task back whatever its project would be now, such as one archived since it was made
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

// Task not archived that holds the key, the newest of them; false for none, for no key, or while the board can't be read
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

// Fields of a task to change, nil keeping them; a result only on a done task, with the summary and metadata of its last completion
type Edit struct {
	Title, Body *string
	Priority    *int
	Result      *string
	Summary     *string
	Metadata    map[string]any
	// Writable replaces the folders its worker changes without asking.
	Writable *[]string
}

// Changes the fields the edit sets; a result rewrites the summary and metadata of the task's last completion, or records one, the secrets
// in them masked as a completion masks them
func (s *Store) Edit(ctx context.Context, id string, edit Edit, actor string) (Landed, error) {
	switch {
	case edit.Title == nil && edit.Body == nil && edit.Priority == nil && edit.Result == nil && edit.Writable == nil:
		return Landed{}, errors.New("There is nothing to change: give a title, details, a priority, a result or Writable folders.")
	case edit.Title != nil && strings.TrimSpace(*edit.Title) == "":
		return Landed{}, errors.New("A task needs a title.")
	case edit.Result == nil && (edit.Summary != nil || edit.Metadata != nil):
		return Landed{}, errors.New("A summary or metadata goes with a result: give the result too.")
	}
	if edit.Result != nil {
		result := strings.TrimSpace(redact.File(*edit.Result, false))
		edit.Result = &result
	}
	if edit.Summary != nil {
		summary := strings.TrimSpace(redact.File(*edit.Summary, false))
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
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s is %s, and a result is set only on a done task", id,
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
		result, err := t.Exec(`UPDATE tasks SET `+strings.Join(sets, ", ")+` WHERE id = ? AND status = ?`, append(args, id, task.Status)...)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s changed while it was edited; look at it again, then edit it", id)}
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
				"summary": strs.Nullable(headline(summary, 400)), "actor": actor}); err != nil {
				return err
			}
		}
		t.fire(task.Assignee, id, hooks.BoardTaskUpdated{Board: t.about(task), Assignee: task.Assignee, Run: task.Run, Changed: changed})
		landed = Landed{Task: id, Run: task.Run, Status: task.Status}
		return nil
	})
	return landed, err
}

// Gives the task to the profile, to nobody for an empty one, the profile named as profiles are, in lower case; source names what gave it
// on its own, such as the default profile setting, which gives only a task nobody was given, so what a person chose meanwhile stays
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
			return &Refusal{Kind: RefusedLive, Message: fmt.Sprintf("a worker is running the task %s, so it stays with %s; stop the worker first "+
				"with /kanban reclaim %s", id, task.Assignee, id)}
		}
		if source != "" && task.Assignee != "" && task.Assignee != profile {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s was given to %s meanwhile, so it stays with them", id,
				task.Assignee)}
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
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s changed while it was given to %s; look at it again, then give it",
				id, cmp.Or(profile, "nobody"))}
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

// Holds the worker of the task to the model, its provider and the reasoning effort from its next run on; an empty model leaves the worker
// on the profile's own model and provider
func (s *Store) SetModel(ctx context.Context, id, model, provider, effort, actor string) (Landed, error) {
	model, provider, effort = strings.TrimSpace(model), strings.TrimSpace(provider), strings.ToLower(strings.TrimSpace(effort))
	if provider != "" && model == "" {
		return Landed{}, errors.New("A provider goes with a model: name the model of the provider too.")
	}
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status == Archived {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s is archived, so its model is left as it is; /kanban reopen %s "+
				"brings it back first", id, id)}
		}
		result, err := t.Exec(`UPDATE tasks SET model = ?, provider = ?, effort = ? WHERE id = ? AND status = ?`, model, provider, effort, id,
			task.Status)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s changed while its model was set; look at it again, then set it", id)}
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

// Points the task at another workspace from its next run on: the kind, the folder and the branch, checked as those of a new task are, a
// dir with no folder of its own in the workdir the board names, and a task of a project not archived in a worktree of the repository of
// its main folder or in that folder itself. Refused while a worker runs it and once it is done or archived. The workspace it had is left as
// it was, and the landing's note names it when it is a folder of this computer
func (s *Store) Rehome(ctx context.Context, id string, workspace Workspace, actor string) (Landed, error) {
	task, err := s.Task(ctx, id)
	if err != nil {
		return Landed{}, err
	}
	if refusal := rehomable(task); refusal != nil {
		return Landed{}, refusal
	}
	spec := Spec{Title: task.Title, Assignee: task.Assignee, Workspace: workspace, Contract: task.Contract, Unlinked: true}
	// The task's project decides where its tree goes while that project is here and not archived; else it works as one of no project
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
			return moved(now, 0, "have its workspace set")
		}
		if err := t.event(id, 0, EventRehomed, map[string]any{"workspace_kind": pointed.Kind, "workspace_path": pointed.Path,
			"branch": pointed.Branch, "previous_kind": now.Workspace.Kind, "previous_path": now.Workspace.Path, "actor": actor}); err != nil {
			return err
		}
		t.fire(now.Assignee, id, hooks.BoardTaskUpdated{Board: t.about(now), Assignee: now.Assignee, Run: now.Run,
			Changed: []string{"workspace"}})
		if before := strings.TrimSpace(now.Workspace.Path); before != "" && before != pointed.Path && fsx.IsDir(fsx.ExpandHome(before)) {
			landed.Note = fmt.Sprintf("The folder it worked in before, %s, is left as it was.", before)
		}
		return nil
	})
	return landed, err
}

// Refusal of a new workspace for a task a worker runs now or that is done or archived, whose workspace no worker of it opens again; nil
// for any other
func rehomable(task Task) *Refusal {
	switch task.Status {
	case Running:
		return &Refusal{Kind: RefusedLive, Message: fmt.Sprintf("a worker is running the task %s in its workspace, so the workspace stays; "+
			"stop the worker first with /kanban reclaim %s", task.ID, task.ID)}
	case Done, Archived:
		return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s is %s, so no worker works in a workspace of it again; "+
			"/kanban reopen %s brings it back first", task.ID, task.Status, task.ID)}
	}
	return nil
}

// Adds the author's comment to the task; its id. A comment the worker of the task writes in a turn of its own is kept as of its run, so
// the worker is never told its own words as a note from someone else
func (s *Store) Comment(ctx context.Context, id, author, body string) (int64, error) {
	run := int64(0)
	if attempt, ok := AttemptOf(ctx); ok && attempt.Board == s.Slug() && attempt.Task == id {
		run = attempt.Run
	}
	var comment int64
	err := s.write(ctx, func(t *tx) error {
		var err error
		comment, err = t.commented(id, author, body, run)
		return err
	})
	return comment, err
}

// Makes the task of the spec inside the transaction, as Create does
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
		return Created{}, fmt.Errorf("There is no task %s on the board for the new task to wait on. /kanban list shows its tasks.",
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
	// The worktree and the branch of a task of a project are named after its id
	if spec.repo != "" {
		spec.Workspace.Path = filepath.Join(spec.repo, ".worktrees", id)
	}
	if spec.slug != "" {
		spec.Workspace.Branch = projects.Branch(spec.slug, id, spec.Title)
	}
	session := cmp.Or(spec.Session, creator.Session)
	if _, err := t.Exec(`INSERT INTO tasks (id, title, body, assignee, status, priority, created_by, created_at, workspace_kind, `+
		`workspace_path, branch, tenant, idempotency_key, max_runtime, max_retries, skills, model, provider, effort, goal, goal_turns, `+
		`session, contract, role, project, writable) VALUES (`+marks(26)+`)`, id, spec.Title, spec.Body, spec.Assignee, status, spec.Priority,
		spec.CreatedBy, epoch(t.now), spec.Workspace.Kind, spec.Workspace.Path, spec.Workspace.Branch, tenant, spec.Key,
		int64(spec.MaxRuntime/time.Second), spec.MaxRetries, jsonText(spec.Skills), spec.Model, spec.Provider, spec.Effort, spec.Goal,
		spec.GoalTurns, session, spec.Contract, spec.Role, spec.Project, jsonText(spec.Writable)); err != nil {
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

// The spec checked and in the shape a task keeps it: words trimmed, the workspace a full path of its kind, a dir with no folder of its own
// in the workdir the board names, the contract as Contract keeps it, and the parents and skills once each
func (s *Store) shape(spec Spec) (Spec, error) {
	spec.Title = strings.TrimSpace(spec.Title)
	// A profile is named in lower case, so a task given to Coder is one of coder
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
		return Spec{}, errors.New("A task needs a title.")
	case workspace.Kind != Scratch && workspace.Kind != Dir && workspace.Kind != Worktree:
		return Spec{}, fmt.Errorf("A workspace is scratch, dir or worktree, not %s.", workspace.Kind)
	case workspace.Branch != "" && workspace.Kind != Worktree:
		return Spec{}, errors.New("A branch is only for a worktree workspace: make the task's workspace a worktree to name one.")
	case workspace.Branch != "" && !git.BranchName(workspace.Branch):
		return Spec{}, fmt.Errorf("git can't name a branch %q. A branch name has no space, control character, two dots in a row, @{ or any "+
			"of ~^:?*[\\, is not @ or HEAD alone, does not start with a dash or end with a dot, has no slash at either end or two in a row, "+
			"and has no part between slashes that starts with a dot or ends with .lock. Name another.", workspace.Branch)
	case spec.Provider != "" && spec.Model == "":
		return Spec{}, errors.New("A provider goes with a model: name the model of the provider too.")
	case spec.MaxRuntime < 0 || spec.MaxRetries < 0 || spec.GoalTurns < 0:
		return Spec{}, errors.New("The limits of a task can't be below zero.")
	}
	if workspace.Path != "" {
		workspace.Path = filepath.Clean(fsx.ExpandHome(workspace.Path))
		if !filepath.IsAbs(workspace.Path) {
			return Spec{}, fmt.Errorf("The folder of a workspace is a full path, such as ~/projects/site, not %s.", spec.Workspace.Path)
		}
	}
	if workspace.Path == "" && workspace.Kind == Dir {
		board, err := s.boards.Board(s.Slug())
		if err != nil {
			return Spec{}, err
		}
		if workspace.Path = board.Workdir; workspace.Path == "" {
			return Spec{}, fmt.Errorf("A dir workspace needs a folder: name one for the task, or give the board one with /kanban boards "+
				"workdir %s <path>.", s.Slug())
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

// Id for a new task that no task of the board has yet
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

// Rewrites the summary, and the metadata when given, of the last completed run of a done task to the result's, or records a completed run
// with them when it has none; the run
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

// Closes the run with how it ended at the time of the transaction while it is still open; whether it was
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

// Records a run that began and ended at the time of the transaction, for a change that closed no open run, such as a person completing a task
// nobody claimed; its id
func (t *tx) synthesize(task Task, lane, outcome, summary string, metadata map[string]any) (int64, error) {
	result, err := t.Exec(`INSERT INTO task_runs (task_id, profile, lane, claim, max_runtime, started_at, ended_at, outcome, summary, `+
		`metadata) VALUES (?, ?, ?, '', ?, ?, ?, ?, ?, ?)`, task.ID, task.Assignee, lane, int64(task.MaxRuntime/time.Second), epoch(t.now),
		epoch(t.now), outcome, summary, jsonText(metadata))
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

// Board and task a firing of the hooks of the task names, with the profile whose settings run them
func (t *tx) about(task Task) hooks.Board {
	return hooks.Board{Board: t.store.Slug(), Task: task.ID, Profile: t.store.settings(task.Assignee).Profile()}
}

// Failed runs in a row after which a task that names no limit of its own is blocked, as the shared settings give it
func (s *Store) failureLimit() int {
	return max(s.settings("").GetInt(kanbanconfig.FailureLimit), 1)
}

// Refusal of a change a person or a planner asks of a task an attempt runs now, nil when the caller holds the run, forces the change, or no
// attempt of the task is alive
func (s *Store) busy(task Task, run int64, force bool) error {
	if run != 0 || force || task.Status != Running || !s.Alive(task.ID) {
		return nil
	}
	return &Refusal{Kind: RefusedLive, Message: fmt.Sprintf("a worker is running the task %s now, so it was left as it is; wait for the "+
		"worker to hand it back, or stop it first with /kanban reclaim %s", task.ID, task.ID)}
}

// Refusal of a change the task's status or open run no longer allows
func moved(task Task, run int64, what string) *Refusal {
	if run != 0 && task.Run != run {
		return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the run %d is no longer the open run of the task %s, which is %s now, so it "+
			"can't %s", run, task.ID, task.Status, what)}
	}
	return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s is %s, so it can't %s", task.ID, task.Status, what)}
}

// Refusal of a change while parents of the task are not done
func waiting(task string, open []Task) *Refusal {
	parts := make([]string, len(open))
	for i, parent := range open {
		parts[i] = parent.ID + " (" + parent.Status + ")"
	}
	return &Refusal{Kind: RefusedParents, Message: fmt.Sprintf("unsatisfied parent dependencies: %s; complete the parents first, or "+
		"/kanban unlink <parent> %s", strings.Join(parts, ", "), task)}
}

// Run a change is guarded on as a column value: NULL for none
func orNull(run int64) any {
	if run == 0 {
		return nil
	}
	return run
}

// First line of the text that is not blank, at most n characters; empty for none
func headline(text string, n int) string {
	for line := range strings.SplitSeq(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return strs.Head(line, n)
		}
	}
	return ""
}

// The words trimmed, blank ones left out, each once in the order given; never nil
func trimmed(words []string) []string {
	out := []string{}
	for _, word := range words {
		if word = strings.TrimSpace(word); word != "" && !slices.Contains(out, word) {
			out = append(out, word)
		}
	}
	return out
}
