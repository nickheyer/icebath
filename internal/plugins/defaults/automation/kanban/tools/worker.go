package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum number of finish nudges sent to a worker that ends a turn without calling a handoff tool.
const nudges = 2

// Nudge prompt returned by Hold when a worker ends its turn without a terminal board tool call.
const handIn = "[System: You are an icebath board worker. A plain-text reply is NOT a terminal state for the board.\n\n" +
	"Task `%s` has not been handed off: this session did not make a terminal board call (`kanban_complete` / `kanban_request_review` / " +
	"`kanban_block`). Ending now causes a protocol violation (clean exit with the card still `running`).\n\n" +
	"Do this immediately in your next response, and do not narrate intent:\n" +
	"1. Finish any remaining deliverable (write the required file(s) now).\n" +
	"2. Call `kanban_complete(summary=..., artifacts=[...])` if the work is done and does not need review, `kanban_request_review(summary=...)` " +
	"if it is a code change that needs same-card review, OR `kanban_block(reason=...)` if you are blocked. Reviewers approve with " +
	"`kanban_complete` or send the card back with `kanban_request_changes(reason=...)`.\n\n" +
	"Never end a turn with only a promise of future action. Repeated protocol violations will block this task and require manual " +
	"intervention.]"

// Reminder appended to the low-step-budget warning for board workers.
const remind = "While tools are still available, call kanban_complete only if all task requirements are verified, or " +
	"kanban_request_review if it is ready for review. Otherwise persist a kanban_comment handoff and continue. A diff or commit alone is " +
	"not completion evidence."

// Hold nudges a board worker up to nudges times if it ends a turn while its task run is still open and StopNudge is enabled.
func (r registrant) Hold(ctx context.Context, env *tools.Env, ending tools.Ending) string {
	attempt, ok := board.AttemptOf(ctx)
	if !ok || !worker(env) || env.Config == nil || !env.Config.GetBool(kanbanconfig.StopNudge) || ending.Attempt >= nudges {
		return ""
	}
	store, err := r.boards.Open(attempt.Board)
	if err != nil {
		log.Debug().Str("board", attempt.Board).Err(err).
			Msg("Failed to open board while checking worker handoff")
		return ""
	}
	run, open, err := store.Current(ctx, attempt.Task, attempt.Run)
	if err != nil {
		log.Debug().Str("board", attempt.Board).Str("task", attempt.Task).Int64("run", attempt.Run).Err(err).
			Msg("Failed to read run while checking worker handoff")
		return ""
	}
	// Ignore turns from sessions other than the one bound to this run.
	if !open || run.Session != "" && ending.Session != "" && run.Session != ending.Session {
		return ""
	}
	log.Info().Str("board", attempt.Board).Str("task", attempt.Task).Int("attempt", ending.Attempt+1).
		Msg("Nudged board worker to submit terminal handoff")
	return fmt.Sprintf(handIn, attempt.Task)
}

// Default fraction of step budget at which board workers receive a low-budget reminder.
const warnAt = 0.9

// completes reports whether the caller is a board worker with kanban_complete enabled.
func completes(ctx context.Context, env *tools.Env) bool {
	if _, ok := board.AttemptOf(ctx); !ok || !worker(env) {
		return false
	}
	return env.Config == nil || !slices.Contains(env.Config.GetStringSlice(toolsconfig.Disabled), "kanban_complete")
}

// Remind returns the kanban handoff reminder for low-step-budget warnings in board worker turns.
func (registrant) Remind(ctx context.Context, env *tools.Env, used, limit int) string {
	if !completes(ctx, env) {
		return ""
	}
	return remind
}

// Warns returns warnAt for board workers when their profile does not configure a custom step-budget threshold.
func (registrant) Warns(ctx context.Context, env *tools.Env) float64 {
	if !completes(ctx, env) {
		return 0
	}
	return warnAt
}

// show returns full task details, dependency relations, comments, recent events, runs, worker context, and diagnostics.
func (r registrant) show(ctx context.Context, c *call) (string, error) {
	id, ok := c.target()
	if !ok {
		return tools.JSON(ordered{{"current_task", nil}, {"hint", "This session has no default task to show. Call kanban_list to see " +
			"task ids, then kanban_show(task_id=<id>)."}}), nil
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	task, err := store.Task(ctx, id)
	if err != nil {
		return "", absent(err, id)
	}
	parents, err := store.Parents(ctx, id)
	if err != nil {
		return "", err
	}
	children, err := store.Children(ctx, id)
	if err != nil {
		return "", err
	}
	comments, err := store.Comments(ctx, id)
	if err != nil {
		return "", err
	}
	events, _, err := store.Events(ctx, board.EventQuery{Task: id, Limit: 50})
	if err != nil {
		return "", err
	}
	runs, err := store.Runs(ctx, id)
	if err != nil {
		return "", err
	}
	briefing, err := store.Context(ctx, id)
	if err != nil {
		return "", err
	}
	// Diagnostics are supplemental, so a failure omits them instead of failing kanban_show.
	diagnoses, err := store.Diagnose(ctx, id, r.plans.Health())
	if err != nil {
		log.Debug().Str("board", store.Slug()).Str("task", id).Err(err).
			Msg("Failed to compute task diagnostics for kanban_show")
	}
	open := []ordered{}
	for _, parent := range parents {
		if parent.Status != board.Done && parent.Status != board.Archived {
			open = append(open, ordered{{"id", parent.ID}, {"status", parent.Status}})
		}
	}
	notes := make([]ordered, len(comments))
	for i, comment := range comments {
		notes[i] = ordered{{"author", comment.Author}, {"body", comment.Body}, {"created_at", comment.At.Unix()}}
	}
	happened := make([]ordered, len(events))
	for i, event := range events {
		happened[i] = ordered{{"kind", event.Kind}, {"payload", event.Payload}, {"created_at", event.At.Unix()},
			{"run_id", number(event.Run)}}
	}
	attempts := make([]ordered, len(runs))
	for i, run := range runs {
		status := run.Outcome
		if run.Ended.IsZero() {
			status = board.Running
		}
		attempts[i] = ordered{{"id", run.ID}, {"profile", strs.Nullable(run.Profile)}, {"lane", run.Lane}, {"status", status},
			{"outcome", strs.Nullable(run.Outcome)}, {"summary", strs.Nullable(run.Summary)}, {"error", strs.Nullable(run.Error)},
			{"metadata", run.Metadata}, {"started_at", stamp(run.Started)}, {"ended_at", stamp(run.Ended)}}
	}
	warnings := make([]ordered, len(diagnoses))
	for i, diagnosis := range diagnoses {
		actions := []string{}
		for _, action := range diagnosis.Actions {
			if action.Kind == board.ActionCommand {
				actions = append(actions, action.Label)
			}
		}
		warnings[i] = ordered{{"kind", diagnosis.Kind}, {"severity", diagnosis.Severity}, {"title", diagnosis.Title},
			{"detail", diagnosis.Detail}, {"actions", actions}}
	}
	return tools.JSON(ordered{{"task", fields(task)}, {"parents", ids(parents)}, {"unsatisfied_parents", open}, {"children", ids(children)},
		{"comments", notes}, {"events", happened}, {"runs", attempts}, {"worker_context", briefing},
		{"live", task.Status == board.Running && store.Alive(id)}, {"warnings", warnings}}), nil
}

// fields formats a board.Task into the ordered JSON map returned by kanban_show.
func fields(task board.Task) ordered {
	return ordered{{"id", task.ID}, {"title", task.Title}, {"body", strs.Nullable(task.Body)}, {"assignee", strs.Nullable(task.Assignee)},
		{"status", task.Status}, {"tenant", strs.Nullable(task.Tenant)}, {"priority", task.Priority},
		{"workspace_kind", task.Workspace.Kind}, {"workspace_path", strs.Nullable(task.Workspace.Path)},
		{"branch", strs.Nullable(task.Workspace.Branch)}, {"project_id", strs.Nullable(task.Project)},
		{"created_by", strs.Nullable(task.CreatedBy)}, {"created_at", stamp(task.Created)},
		{"started_at", stamp(task.Started)}, {"completed_at", stamp(task.Completed)}, {"result", strs.Nullable(task.Result)},
		{"current_run_id", number(task.Run)}, {"model_override", strs.Nullable(task.Model)},
		{"provider_override", strs.Nullable(task.Provider)}, {"reasoning_effort", strs.Nullable(task.Effort)},
		{"skills", strs.List(task.Skills)}, {"goal_mode", task.Goal}, {"completion_contract", strs.Nullable(task.Contract)},
		{"block_kind", strs.Nullable(task.BlockKind)}, {"last_failure_error", strs.Nullable(task.LastFailure)}}
}

// ids extracts task IDs from a slice of tasks.
func ids(tasks []board.Task) []string {
	out := make([]string, len(tasks))
	for i, task := range tasks {
		out[i] = task.ID
	}
	return out
}

// complete marks a task done with its summary, result, metadata, and preserved artifacts.
func (r registrant) complete(ctx context.Context, c *call) (string, error) {
	id, err := c.task(noTask)
	if err != nil {
		return "", err
	}
	if err := c.own(id); err != nil {
		return "", err
	}
	run, err := c.run()
	if err != nil {
		return "", err
	}
	summary, result := c.kept("summary"), c.kept("result")
	cards, checked, err := c.list("created_cards", "task ids")
	if err != nil {
		return "", err
	}
	artifacts, _, err := c.list("artifacts", "file paths")
	if err != nil {
		return "", err
	}
	metadata, err := c.metadata()
	if err != nil {
		return "", err
	}
	if len(artifacts) > 0 {
		metadata = folded(metadata, artifacts)
	}
	if summary == "" && result == "" {
		return "", refused("provide at least one of: summary (preferred), result")
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	task, err := store.Task(ctx, id)
	if err != nil {
		return "", absent(err, id)
	}
	if err := r.gate(ctx, c, task, cmp.Or(summary, result)); err != nil {
		return "", err
	}
	done := board.Completion{Run: run, Summary: summary, Result: result, Metadata: metadata, Artifacts: artifacts, Actor: c.actor}
	if checked {
		done.Cards = cards
	}
	if c.worker {
		done.Session = c.SessionID
	}
	landed, made, err := store.Complete(ctx, id, done)
	if err != nil {
		return "", completion(id, err)
	}
	// Fall back to the attachments created during Complete if reloading the attachment list fails.
	kept, err := store.Attachments(ctx, id)
	if err != nil {
		log.Debug().Str("board", store.Slug()).Str("task", id).Err(err).Msg("Failed to reload attachments after task completion")
		kept = made
	}
	return succeeded(field{"task_id", id}, field{"run_id", number(newest(ctx, store, landed))}, field{"attachments", files(kept)}), nil
}

// completion maps board completion refusals to model-facing error messages.
func completion(id string, err error) error {
	refusal, ok := errors.AsType[*board.Refusal](err)
	if !ok {
		return wrapped(err, "could not complete %s: %s", id)
	}
	switch refusal.Kind {
	case board.RefusedArtifacts:
		return refused(fmt.Sprintf("kanban_complete could not preserve the declared artifacts: %s. Your task is still in-flight and its "+
			"scratch workspace was kept. Fix the artifact path or storage error, then retry kanban_complete with the same handoff.",
			refusal.Message))
	case board.RefusedLive:
		return refused(fmt.Sprintf("kanban_complete refused: %s. Nothing changed. Wait for the worker to finish, or an operator can run "+
			"`/kanban complete %s --force`.", refusal.Message, id))
	case board.RefusedGate:
		return refused(fmt.Sprintf("kanban_complete refused: %s. Nothing changed.", refusal.Message))
	case board.RefusedPhantom:
		return refused(fmt.Sprintf("kanban_complete blocked: the following created_cards do not exist or were not created by this "+
			"worker: %s. Your task is still in-flight (no state change). Retry kanban_complete with the same summary/metadata and either "+
			"drop these ids from created_cards, or pass created_cards=[] to skip the card-claim check entirely.",
			strings.Join(refusal.Cards, ", ")))
	case board.RefusedEvidence:
		return refused(fmt.Sprintf("kanban_complete blocked: %s. Your task is still in-flight (no state change). Retry kanban_complete "+
			"with a non-empty summary or result describing what was done.", refusal.Message))
	case board.RefusedAcceptance:
		return refused(refusal.Message)
	}
	return refused(fmt.Sprintf("could not complete %s: %s", id, refusal.Message))
}

// block stops work on a task and routes it by block kind. Goal-mode tasks only allow dependency or needs_input.
func (r registrant) block(ctx context.Context, c *call) (string, error) {
	id, err := c.task(noTask)
	if err != nil {
		return "", err
	}
	if err := c.own(id); err != nil {
		return "", err
	}
	run, err := c.run()
	if err != nil {
		return "", err
	}
	reason := c.kept("reason")
	if reason == "" {
		return "", refused("reason is required: explain what input you need")
	}
	kind := strings.ToLower(c.text("kind"))
	if kind != "" && !slices.Contains(blockKinds, kind) {
		return "", refused("kind must be one of " + strings.Join(slices.Sorted(slices.Values(blockKinds)), ", ") + " (or omit it)")
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	task, err := store.Task(ctx, id)
	if err != nil {
		return "", absent(err, id)
	}
	if task.Goal && kind != board.Dependency && kind != board.NeedsInput {
		return "", refused(fmt.Sprintf("goal_mode tasks can only block with kind in dependency, needs_input (got %s). If the task is "+
			"actually finished or cannot proceed for another reason, call kanban_complete instead. The completion judge will evaluate it.",
			cmp.Or(kind, "nothing")))
	}
	landed, err := store.Block(ctx, id, board.Blocking{Run: run, Reason: reason, Kind: kind, Actor: c.actor})
	if err != nil {
		return "", wrapped(err, "could not block %s: %s", id)
	}
	more := []field{{"block_kind", strs.Nullable(landed.Kind)}}
	if landed.Asked != "" {
		more = append(more, field{"requested_kind", landed.Asked}, field{"note", landed.Note})
	}
	return moved(ctx, store, landed, more...), nil
}

// schedule defers a task until a specified future timestamp or manual unblock.
func (r registrant) schedule(ctx context.Context, c *call) (string, error) {
	id, err := c.task(noTask)
	if err != nil {
		return "", err
	}
	if err := c.own(id); err != nil {
		return "", err
	}
	run, err := c.run()
	if err != nil {
		return "", err
	}
	if value := c.Args["reason"]; value != nil {
		if _, ok := value.(string); !ok {
			return "", refused("reason must be a string")
		}
	}
	reason := c.kept("reason")
	until, err := c.until()
	if err != nil {
		return "", err
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	task, err := store.Task(ctx, id)
	if err != nil {
		return "", absent(err, id)
	}
	if task.Goal {
		return "", refused("goal_mode tasks cannot be scheduled: use kanban_block with kind in dependency, needs_input for a genuine " +
			"external blocker, or kanban_complete so the completion judge can evaluate it.")
	}
	landed, err := store.Schedule(ctx, id, board.Scheduling{Run: run, Reason: reason, Until: until, Actor: c.actor})
	if err != nil {
		return "", wrapped(err, "could not schedule %s: %s", id)
	}
	more := []field{{"reason", strs.Nullable(reason)}}
	if !until.IsZero() {
		more = append(more, field{"until", until.UTC().Format(time.RFC3339)})
	}
	return moved(ctx, store, landed, more...), nil
}

// Supported timestamp layouts without timezone suffixes (interpreted in local time).
var moments = []string{"2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02"}

// until parses the optional until argument and ensures it lies in the future.
func (c *call) until() (time.Time, error) {
	text := c.text("until")
	if text == "" {
		return time.Time{}, nil
	}
	at, ok := when(text)
	switch {
	case !ok:
		return time.Time{}, refused("until must be an RFC 3339 time such as 2026-12-01T09:00:00Z, or a duration from now such as 2h or 3d, " +
			"not " + text)
	case !at.After(time.Now()):
		// Reject past timestamps because they would wake immediately on the next dispatch pass.
		return time.Time{}, refused("until must be in the future; " + text + " has already passed. Provide a future time or a duration " +
			"such as 2h or 3d.")
	}
	return at, nil
}

// when parses an RFC 3339 timestamp, local date/time layout, or relative duration string.
func when(text string) (time.Time, bool) {
	if at, err := time.Parse(time.RFC3339, text); err == nil {
		return at, true
	}
	for _, layout := range moments {
		if at, err := time.ParseInLocation(layout, text, time.Local); err == nil {
			return at, true
		}
	}
	if length, ok := runner.Interval(text); ok {
		return time.Now().Add(length), true
	}
	return time.Time{}, false
}

// review submits a task to the review lane, assigning an optional reviewer profile and preserving declared artifacts.
func (r registrant) review(ctx context.Context, c *call) (string, error) {
	id, err := c.task(noTask)
	if err != nil {
		return "", err
	}
	if err := c.own(id); err != nil {
		return "", err
	}
	run, err := c.run()
	if err != nil {
		return "", err
	}
	summary := c.kept("summary")
	if summary == "" {
		return "", refused("summary is required: describe what was implemented and how it was verified so the reviewer has context")
	}
	metadata, err := c.metadata()
	if err != nil {
		return "", err
	}
	artifacts, _, err := c.list("artifacts", "file paths")
	if err != nil {
		return "", err
	}
	if len(artifacts) > 0 {
		metadata = folded(metadata, artifacts)
	}
	// Record the worker session ID on the review run metadata just as completion does.
	if c.worker && c.SessionID != "" {
		if metadata == nil {
			metadata = map[string]any{}
		}
		metadata["worker_session_id"] = c.SessionID
	}
	// Normalize reviewer profile names to lowercase.
	reviewer := strings.ToLower(c.text("reviewer"))
	if reviewer != "" {
		if profiles := r.boards.Profiles(); !slices.Contains(profiles, reviewer) {
			return "", refused(fmt.Sprintf("reviewer profile %s does not exist locally. Profiles: %s", reviewer,
				strings.Join(profiles, ", ")))
		}
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	task, err := store.Task(ctx, id)
	if err != nil {
		return "", absent(err, id)
	}
	if err := r.gate(ctx, c, task, summary); err != nil {
		return "", err
	}
	landed, _, err := store.RequestReview(ctx, id, board.ReviewRequest{Run: run, Summary: summary, Reviewer: reviewer, Metadata: metadata,
		Artifacts: artifacts, Actor: c.actor})
	if refusal, ok := errors.AsType[*board.Refusal](err); ok && refusal.Kind == board.RefusedArtifacts {
		return "", refused(fmt.Sprintf("kanban_request_review could not preserve the declared artifacts: %s. Your task is still "+
			"in-flight (no state change) and its scratch workspace was kept. Fix the artifact path or storage error, then retry "+
			"kanban_request_review with the same handoff.", refusal.Message))
	}
	if err != nil {
		return "", wrapped(err, "could not request review for %s: %s", id)
	}
	return moved(ctx, store, landed), nil
}

// changes returns a reviewed task to its implementer with required rework instructions.
func (r registrant) changes(ctx context.Context, c *call) (string, error) {
	id, err := c.task(noTask)
	if err != nil {
		return "", err
	}
	if err := c.own(id); err != nil {
		return "", err
	}
	run, err := c.run()
	if err != nil {
		return "", err
	}
	reason := c.kept("reason")
	if reason == "" {
		return "", refused("reason is required: describe the changes needed")
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	landed, implementer, err := store.RequestChanges(ctx, id, run, reason, c.actor)
	if err != nil {
		return "", wrapped(err, "could not request changes for %s: %s", id)
	}
	return moved(ctx, store, landed, field{"implementer", strs.Nullable(implementer)}), nil
}

// heartbeat records worker liveness on the task run, rejecting non-owning callers while a live worker holds the task.
func (r registrant) heartbeat(ctx context.Context, c *call) (string, error) {
	id, err := c.task(noTask)
	if err != nil {
		return "", err
	}
	if err := c.own(id); err != nil {
		return "", err
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	// Require the heartbeat to come from the bound run's session while a live worker is running.
	run := c.attempt.Run
	if !c.worker {
		task, err := store.Task(ctx, id)
		if err != nil {
			return "", wrapped(err, "could not heartbeat %s: %s", id)
		}
		if task.Status == board.Running && task.Run != 0 && store.Alive(id) {
			held, _, err := store.Current(ctx, id, task.Run)
			if err != nil {
				return "", err
			}
			if held.Session == "" || held.Session != c.SessionID {
				return "", refused(fmt.Sprintf("could not heartbeat %s: a live worker is running it and only that worker can send "+
					"its heartbeat", id))
			}
			run = task.Run
		}
	}
	if err := store.Beat(ctx, id, run, c.kept("note"), true); err != nil {
		return "", wrapped(err, "could not heartbeat %s: %s", id)
	}
	return succeeded(field{"task_id", id}), nil
}
