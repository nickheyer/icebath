package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Summaries of the tasks of the board the filters take, ready tasks moved on first: each with the tasks it waits on and the tasks that
// wait on it, how many there are, and the profiles of this computer
func (r registrant) list(ctx context.Context, c *call) (string, error) {
	if worker(c.Env) {
		return "", orchestrating(c.tool)
	}
	archived, err := c.flag("include_archived")
	if err != nil {
		return "", err
	}
	limit, given, err := c.whole("limit")
	switch {
	case err != nil:
		return "", err
	case !given:
		limit = listRows
	case limit < 1:
		return "", refused("limit must be >= 1")
	case limit > maxRows:
		return "", refused(fmt.Sprintf("limit must be <= %d", maxRows))
	}
	status := strings.ToLower(c.text("status"))
	if status != "" && !slices.Contains(board.Statuses, status) {
		return "", refused(c.tool + ": status must be one of " + strings.Join(slices.Sorted(slices.Values(board.Statuses)), ", "))
	}
	// The project by its slug, id or name, or none for the tasks linked to no project
	project, unlinked := c.text("project"), false
	switch {
	case board.NoProject(project):
		project, unlinked = "", true
	case project != "":
		if project, err = r.boards.ProjectID(project); err != nil {
			return "", refused(err.Error())
		}
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	promoted, err := store.Recompute(ctx, 0)
	if err != nil {
		return "", err
	}
	tasks, err := store.Tasks(ctx, board.Filter{Assignee: c.text("assignee"), Status: status, Tenant: c.text("tenant"), Project: project,
		Unlinked: unlinked, Archived: archived, Limit: limit + 1})
	if err != nil {
		return "", err
	}
	// The list is cut at the call's row limit, the model's context budget for it, and the result sets truncated and next_limit
	truncated := len(tasks) > limit
	if truncated {
		tasks = tasks[:limit]
	}
	rows := make([]ordered, len(tasks))
	for i, task := range tasks {
		parents, err := store.Parents(ctx, task.ID)
		if err != nil {
			return "", err
		}
		children, err := store.Children(ctx, task.ID)
		if err != nil {
			return "", err
		}
		rows[i] = ordered{{"id", task.ID}, {"title", task.Title}, {"assignee", strs.Nullable(task.Assignee)}, {"status", task.Status},
			{"priority", task.Priority}, {"tenant", strs.Nullable(task.Tenant)}, {"workspace_kind", task.Workspace.Kind},
			{"workspace_path", strs.Nullable(task.Workspace.Path)}, {"project_id", strs.Nullable(task.Project)},
			{"created_by", strs.Nullable(task.CreatedBy)},
			{"created_at", stamp(task.Created)}, {"started_at", stamp(task.Started)}, {"completed_at", stamp(task.Completed)},
			{"current_run_id", number(task.Run)}, {"model_override", strs.Nullable(task.Model)},
			{"provider_override", strs.Nullable(task.Provider)}, {"parents", ids(parents)}, {"children", ids(children)},
			{"parent_count", len(parents)}, {"child_count", len(children)}}
	}
	var next any
	if truncated && limit < maxRows {
		next = min(limit*2, maxRows)
	}
	return tools.JSON(ordered{{"tasks", rows}, {"count", len(rows)}, {"limit", limit}, {"truncated", truncated}, {"next_limit", next},
		{"promoted", promoted}, {"profiles", strs.List(r.boards.Profiles())}}), nil
}

// Puts a new task on the board for a profile of this computer: a worker's task takes the tenant, the session and the follows of the
// worker's own, any other the session it was made in, which follows it when the profile follows the tasks it makes
func (r registrant) create(ctx context.Context, c *call) (string, error) {
	title := c.text("title")
	if title == "" {
		return "", refused("title is required")
	}
	// A profile is named in lower case, so a task given to Coder is one of coder
	assignee := strings.ToLower(c.text("assignee"))
	if assignee == "" {
		return "", refused("assignee is required: give the profile that should execute this task (the dispatcher will only spawn tasks " +
			"with an assignee)")
	}
	model, provider := c.text("model"), c.text("provider")
	if provider != "" && model == "" {
		return "", refused(`"provider" requires "model" to be set as well`)
	}
	if profiles := r.boards.Profiles(); !slices.Contains(profiles, assignee) {
		return "", refused(fmt.Sprintf("There is no profile named %s. The profiles are %s.", assignee, strs.And(profiles)))
	}
	effort := strings.ToLower(c.text("reasoning_effort"))
	if effort != "" && !slices.Contains(efforts, effort) {
		return "", refused("reasoning_effort must be one of " + strings.Join(efforts, ", "))
	}
	spec := board.Spec{Title: title, Body: c.kept("body"), Assignee: assignee, Tenant: c.text("tenant"), Key: c.text("idempotency_key"),
		Model: model, Provider: provider, Effort: effort, Contract: c.text("completion_contract"), CreatedBy: c.actor,
		Workspace: board.Workspace{Kind: c.text("workspace_kind"), Path: c.text("workspace_path")}}
	// The word none in any case, or -, links the task to no project, so neither the worker's own task nor the board gives it one
	if project := c.text("project"); board.NoProject(project) {
		spec.Unlinked = true
	} else {
		spec.Project = project
	}
	var err error
	for _, flag := range []struct {
		name string
		to   *bool
	}{{"triage", &spec.Triage}, {"blocked", &spec.Blocked}, {"goal_mode", &spec.Goal}} {
		if *flag.to, err = c.flag(flag.name); err != nil {
			return "", err
		}
	}
	var runtime int
	for _, count := range []struct {
		name string
		to   *int
	}{{"priority", &spec.Priority}, {"max_runtime_seconds", &runtime}, {"goal_max_turns", &spec.GoalTurns}} {
		if *count.to, _, err = c.whole(count.name); err != nil {
			return "", err
		}
	}
	// Seconds past what a length of time holds would wrap around into a limit nobody asked for
	if most := int64(time.Duration(math.MaxInt64) / time.Second); int64(runtime) > most {
		return "", refused(fmt.Sprintf("max_runtime_seconds must be at most %d", most))
	}
	spec.MaxRuntime = time.Duration(runtime) * time.Second
	if spec.Parents, _, err = c.list("parents", "task ids"); err != nil {
		return "", err
	}
	if spec.Skills, _, err = c.list("skills", "skill names"); err != nil {
		return "", err
	}
	if c.worker {
		spec.Creator, spec.Tenant = c.attempt.Task, cmp.Or(spec.Tenant, c.attempt.Tenant)
	} else {
		spec.Session = c.SessionID
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	created, err := store.Create(ctx, spec)
	if err != nil {
		return "", err
	}
	task, gated := created.Task, created.Gated
	// A task the key found was made before, so what it waits on is read from its parents as they are now
	if created.Existing && task.Status == board.Todo {
		parents, err := store.Parents(ctx, task.ID)
		if err != nil {
			return "", err
		}
		for _, parent := range parents {
			if parent.Status != board.Done && parent.Status != board.Archived {
				gated = parent.ID
				break
			}
		}
	}
	more := []field{{"task_id", task.ID}, {"status", task.Status}, {"workspace_kind", task.Workspace.Kind},
		{"workspace_path", strs.Nullable(task.Workspace.Path)}, {"branch", strs.Nullable(task.Workspace.Branch)},
		{"project_id", strs.Nullable(task.Project)}, {"gated", gated != ""}}
	if gated != "" {
		more = append(more, field{"gated_by", gated})
	}
	if created.Existing {
		more = append(more, field{"existing", true})
	}
	more = append(more, field{"subscribed", r.follow(ctx, c, store, task.ID)})
	if task.Status == board.Ready {
		if waits := r.dispatcher.Presence(task.Assignee); waits != "" {
			more = append(more, field{"waits", waits})
		}
	}
	return succeeded(more...), nil
}

// Has the session a task was made in follow it, when the profile follows the tasks it makes: a chat of a chat app hears of the task and
// wakes on it, a session of a window gets notes. A worker's task follows what the worker's own task follows. Whether anything follows the
// task
func (r registrant) follow(ctx context.Context, c *call, store *board.Store, id string) bool {
	if worker(c.Env) {
		follows, err := store.Subscriptions(ctx, id, nil)
		return err == nil && len(follows) > 0
	}
	if c.SessionID == "" || !c.Env.Config.GetBool(kanbanconfig.Follow) {
		return false
	}
	records, err := r.host.Store(c.Env.Config)
	if err != nil {
		log.Warn().Str("task", id).Err(err).Msg("A new board task could not be followed because the sessions can't be read")
		return false
	}
	session, err := records.Get(ctx, c.SessionID)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		// A call made in no session the store keeps has nowhere to be told of the task
		return false
	case err != nil:
		log.Warn().Str("task", id).Str("session", c.SessionID).Err(err).
			Msg("A new board task could not be followed by its creating session")
		return false
	}
	profile := cmp.Or(session.GetProfile(), c.actor)
	sub := board.Subscription{Task: id, Place: board.PlaceSession, Chat: session.GetId(), Profile: profile, Mode: board.ModeNotify}
	// A session a chat app has now follows in its chat. One the user took back to this computer follows in the session
	if peer, surface := session.GetPeer(), sessions.Surface(session); peer.GetChatId() != "" && !access.Local(surface) {
		// The server or workspace the chat is part of, which an app posts into the chat through, is kept with where the session came
		// from. An origin that does not read leaves it out
		var origin struct {
			Scope string `json:"scope_id"`
		}
		json.Unmarshal([]byte(peer.GetOrigin()), &origin)
		sub = board.Subscription{Task: id, Place: surface, Chat: peer.GetChatId(), Thread: peer.GetThreadId(),
			Kind: peer.GetChatType(), Person: peer.GetUserId(), Scope: origin.Scope, Profile: profile, Mode: board.ModeBoth}
	}
	if _, err := store.Subscribe(ctx, sub); err != nil {
		log.Warn().Str("task", id).Str("place", sub.Place).Err(err).
			Msg("A new board task could not be followed by its creating session")
		return false
	}
	return true
}

// Sends a blocked or scheduled task back to work, to todo while a parent is open
func (r registrant) unblock(ctx context.Context, c *call) (string, error) {
	if worker(c.Env) {
		return "", orchestrating(c.tool)
	}
	id := c.text("task_id")
	if id == "" {
		return "", refused("task_id is required")
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	landed, err := store.Unblock(ctx, id, "", c.actor)
	if err != nil {
		return "", wrapped(err, "could not unblock %s: %s", id)
	}
	return succeeded(field{"task_id", id}, field{"status", landed.Status}), nil
}

// Makes the child wait on the parent. A worker linking its own running task as the child passes its run, so the task may then block on
// the parent
func (r registrant) link(ctx context.Context, c *call) (string, error) {
	parent, child := c.text("parent_id"), c.text("child_id")
	if parent == "" || child == "" {
		return "", refused("both parent_id and child_id are required")
	}
	if parent == child {
		return "", refused(c.tool + ": a task cannot depend on itself")
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	var missing []string
	for _, id := range []string{parent, child} {
		if _, err := store.Task(ctx, id); errors.Is(err, board.ErrNoTask) {
			missing = append(missing, id)
		} else if err != nil {
			return "", err
		}
	}
	if len(missing) > 0 {
		return "", refused(c.tool + ": unknown task(s): " + strings.Join(missing, ", "))
	}
	var run int64
	if c.worker && child == c.attempt.Task {
		run = c.attempt.Run
	}
	linked, err := store.Link(ctx, parent, child, run, c.actor)
	if err != nil {
		return "", err
	}
	more := []field{{"parent_id", parent}, {"child_id", child}, {"gated", linked.Gated}}
	if linked.Gated {
		more = append(more, field{"gated_by", parent})
	}
	if linked.Demoted {
		more = append(more, field{"demoted", true})
	}
	return succeeded(more...), nil
}

// Adds a note to the thread of any task of the board, the caller's profile its author
func (r registrant) comment(ctx context.Context, c *call) (string, error) {
	id, err := c.task("task_id is required: comments are per-task and this session has no dispatcher-assigned task to default to. " +
		"Discover task ids with kanban_list, or pass the task id you mean.")
	if err != nil {
		return "", err
	}
	body := c.kept("body")
	if body == "" {
		return "", refused("body is required")
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	comment, err := store.Comment(ctx, id, c.actor, body)
	if errors.Is(err, board.ErrNoTask) {
		return "", refused(c.tool + ": unknown task " + id)
	}
	if err != nil {
		return "", err
	}
	return succeeded(field{"task_id", id}, field{"comment_id", comment}), nil
}
