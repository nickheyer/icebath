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

	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// list returns filtered task summaries and available local profiles after recomputing ready tasks.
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
	// Resolve project ID/slug/name, or unlink filter when "none" or "-" is passed.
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
	// Truncate to the requested row limit and expose pagination hints.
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

// create adds a new task on the board, inheriting tenant/subscription from a worker's parent task or the caller's session.
func (r registrant) create(ctx context.Context, c *call) (string, error) {
	title := c.text("title")
	if title == "" {
		return "", refused("title is required")
	}
	// Normalize profile names to lowercase.
	assignee := strings.ToLower(c.text("assignee"))
	if assignee == "" {
		return "", refused("assignee is required: specify the profile that should execute this task (the dispatcher will only spawn tasks " +
			"with an assignee)")
	}
	model, provider := c.text("model"), c.text("provider")
	if provider != "" && model == "" {
		return "", refused(`"provider" requires "model" to be set as well`)
	}
	if profiles := r.boards.Profiles(); !slices.Contains(profiles, assignee) {
		return "", refused(fmt.Sprintf("Unknown profile %s. Available profiles: %s.", assignee, strs.And(profiles)))
	}
	effort := strings.ToLower(c.text("reasoning_effort"))
	if allowed := efforts(); effort != "" && !slices.Contains(allowed, effort) {
		return "", refused("reasoning_effort must be one of " + strings.Join(allowed, ", "))
	}
	spec := board.Spec{Title: title, Body: c.kept("body"), Assignee: assignee, Tenant: c.text("tenant"), Key: c.text("idempotency_key"),
		Model: model, Provider: provider, Effort: effort, Contract: c.text("completion_contract"), CreatedBy: c.actor,
		Workspace: board.Workspace{Kind: c.text("workspace_kind"), Path: c.text("workspace_path")}, By: c.Env.Author, Guard: c.guard()}
	// "none" or "-" explicitly unlinks the task from any parent or board project.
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
	// Prevent int64 overflow when converting seconds to time.Duration.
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
	// For idempotent reuse, check current parent states rather than creation-time gating.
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

// follow subscribes the creating session or gateway chat to task updates if enabled, or reports inherited worker subscriptions.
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
		log.Warn().Str("task", id).Err(err).Msg("Failed to subscribe creating session because session store could not be opened")
		return false
	}
	session, err := records.Get(ctx, c.SessionID)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		// Skip subscription when called from an unpersisted session.
		return false
	case err != nil:
		log.Warn().Str("task", id).Str("session", c.SessionID).Err(err).
			Msg("Failed to subscribe creating session to new task")
		return false
	}
	profile := cmp.Or(session.GetProfile(), c.actor)
	sub := board.Subscription{Task: id, Place: board.PlaceSession, Chat: session.GetId(), Profile: profile, Mode: board.ModeNotify}
	// Follow gateway chat sessions in their chat, and local sessions in the session itself.
	if peer, surface := session.GetPeer(), sessions.Surface(session); peer.GetChatId() != "" && !access.Local(surface) {
		// Extract the workspace or guild scope ID from the serialized peer origin JSON when available.
		var origin struct {
			Scope string `json:"scope_id"`
		}
		json.Unmarshal([]byte(peer.GetOrigin()), &origin)
		sub = board.Subscription{Task: id, Place: surface, Chat: peer.GetChatId(), Thread: peer.GetThreadId(),
			Kind: peer.GetChatType(), Person: peer.GetUserId(), Scope: origin.Scope, Profile: profile, Mode: board.ModeBoth}
	}
	sub.By = c.Env.Author
	if _, err := store.Subscribe(ctx, sub); err != nil {
		log.Warn().Str("task", id).Str("place", sub.Place).Err(err).
			Msg("Failed to subscribe creating session to new task")
		return false
	}
	return true
}

// unblock moves a blocked or scheduled task back to ready (or todo if parents are open).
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

// link adds a parent-to-child dependency edge, passing the worker's run ID when linking its own running task.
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

// comment appends a comment to any task on the board under the caller's profile.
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
	comment, err := store.Comment(ctx, id, c.actor, c.Env.Author, c.guard(), body)
	if errors.Is(err, board.ErrNoTask) {
		return "", refused(c.tool + ": unknown task " + id)
	}
	if err != nil {
		return "", err
	}
	return succeeded(field{"task_id", id}, field{"comment_id", comment}), nil
}

// swarmRoot returns the root_id argument, or for a board worker the root task of the swarm its own task hangs under, found through the
// task's parents.
func (r registrant) swarmRoot(ctx context.Context, c *call, store *board.Store) (string, error) {
	if root := c.text("root_id"); root != "" {
		return root, nil
	}
	if !c.worker {
		return "", refused("root_id is required: this session has no dispatcher-assigned task whose swarm to default to.")
	}
	seen, next := map[string]bool{c.attempt.Task: true}, []string{c.attempt.Task}
	for len(next) > 0 {
		id := next[0]
		next = next[1:]
		parents, err := store.Parents(ctx, id)
		if err != nil {
			return "", err
		}
		for _, parent := range parents {
			switch {
			case parent.Role == board.RoleRoot:
				return parent.ID, nil
			case !seen[parent.ID]:
				seen[parent.ID] = true
				next = append(next, parent.ID)
			}
		}
	}
	return "", refused("Task " + c.attempt.Task + " is not part of a swarm. Pass root_id to name the root task of a swarm.")
}

// blackboard returns the blackboard of a swarm: the latest value of each key, and who posted it under _authors.
func (r registrant) blackboard(ctx context.Context, c *call) (string, error) {
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	root, err := r.swarmRoot(ctx, c, store)
	if err != nil {
		return "", err
	}
	values, err := store.Blackboard(ctx, root)
	if err != nil {
		return "", wrapped(err, "could not read the blackboard of %s: %s", root)
	}
	return succeeded(field{"root_id", root}, field{"blackboard", values}), nil
}

// post puts a value on the blackboard of a swarm under a key, from the caller's profile. A string value that holds JSON is posted as that
// JSON, and any other text as a string.
func (r registrant) post(ctx context.Context, c *call) (string, error) {
	key := c.text("key")
	if key == "" {
		return "", refused("key is required")
	}
	var value any
	switch given := c.Args["value"].(type) {
	case nil:
		return "", refused("value is required")
	case string:
		text := strings.TrimSpace(given)
		if text == "" {
			return "", refused("value is required")
		}
		if json.Unmarshal([]byte(text), &value) != nil {
			value = text
		}
	default:
		value = given
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	root, err := r.swarmRoot(ctx, c, store)
	if err != nil {
		return "", err
	}
	if err := store.Post(ctx, root, c.actor, c.Env.Author, c.guard(), key, redact.Structured("", value)); err != nil {
		return "", wrapped(err, "could not post on the blackboard of %s: %s", root)
	}
	return succeeded(field{"root_id", root}, field{"key", key}), nil
}
