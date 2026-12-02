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

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Times a worker that ends its turn before it handed its task back is sent back to hand it in
const nudges = 2

// What a worker that ends its turn before it handed its task back is sent back with, the task's id filled in
const handIn = "[System: You are an icebath board worker. A plain-text reply is NOT a terminal state for the board.\n\n" +
	"Task `%s` has not been handed off: this session made no terminal board call (`kanban_complete` / `kanban_request_review` / " +
	"`kanban_block`). Ending now causes a protocol violation (clean exit with the card still `running`).\n\n" +
	"Do this immediately in your next response — do not narrate intent:\n" +
	"1. Finish any remaining deliverable (write the required file(s) now).\n" +
	"2. Call `kanban_complete(summary=..., artifacts=[...])` if the work is done and needs no review, `kanban_request_review(summary=...)` " +
	"if it is a code change that needs same-card review, OR `kanban_block(reason=...)` if you are blocked. Reviewers approve with " +
	"`kanban_complete` or send the card back with `kanban_request_changes(reason=...)`.\n\n" +
	"Never end a turn with only a promise of future action. Repeated protocol violations will block this task and require manual " +
	"intervention.]"

// What a worker is told of handing its task back as the steps of one reply run low
const remind = "While tools are still available, call kanban_complete only if all task requirements are verified, or " +
	"kanban_request_review if it is ready for review; otherwise persist a kanban_comment handoff and continue. A diff or commit alone is " +
	"not completion evidence."

// Sends a worker of the board back to hand its task in when it is about to end a turn of its own session with the task's run still open,
// twice at most, while the finish reminder of its profile is on
func (r registrant) Hold(ctx context.Context, env *tools.Env, ending tools.Ending) string {
	attempt, ok := board.AttemptOf(ctx)
	if !ok || !worker(env) || env.Config == nil || !env.Config.GetBool(kanbanconfig.StopNudge) || ending.Attempt >= nudges {
		return ""
	}
	store, err := r.boards.Open(attempt.Board)
	if err != nil {
		log.Debug().Str("board", attempt.Board).Err(err).
			Msg("The board of a worker could not be opened to see whether it handed its task in")
		return ""
	}
	run, open, err := store.Current(ctx, attempt.Task, attempt.Run)
	if err != nil {
		log.Debug().Str("board", attempt.Board).Str("task", attempt.Task).Int64("run", attempt.Run).Err(err).
			Msg("The run of a worker could not be read to see whether it handed its task in")
		return ""
	}
	// A session other than the one the run is bound to holds no turn of the worker, whatever its context carries
	if !open || run.Session != "" && ending.Session != "" && run.Session != ending.Session {
		return ""
	}
	log.Info().Str("board", attempt.Board).Str("task", attempt.Task).Int("attempt", ending.Attempt+1).
		Msg("A worker of the board was sent back to hand its task in")
	return fmt.Sprintf(handIn, attempt.Task)
}

// Share of its steps at which a worker of the board is given the notice of steps running low while its profile sets none
const warnAt = 0.9

// Whether the turn is one of a worker of the board that has kanban_complete among its tools
func completes(ctx context.Context, env *tools.Env) bool {
	if _, ok := board.AttemptOf(ctx); !ok || !worker(env) {
		return false
	}
	return env.Config == nil || !slices.Contains(env.Config.GetStringSlice(toolsconfig.Disabled), "kanban_complete")
}

// How a worker of the board hands its task back, added to the notice of steps running low while kanban_complete is one of its tools
func (registrant) Remind(ctx context.Context, env *tools.Env, used, limit int) string {
	if !completes(ctx, env) {
		return ""
	}
	return remind
}

// A worker of the board is given the notice of steps running low at nine tenths of its steps while its profile sets no point of its own,
// as nobody is there to tell it to save what it did; no other session is spoken for
func (registrant) Warns(ctx context.Context, env *tools.Env) float64 {
	if !completes(ctx, env) {
		return 0
	}
	return warnAt
}

// The task whole: its fields, the tasks around it, its comments, its last fifty events, its runs, the context its worker reads first,
// whether an attempt holds it, and its warnings
func (r registrant) show(ctx context.Context, c *call) (string, error) {
	id, ok := c.target()
	if !ok {
		return tools.JSON(ordered{{"current_task", nil}, {"hint", "This session has no task of its own to show. Call kanban_list to see " +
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
	// The warnings tell more of the task, so warnings that can't be worked out are left out rather than the task
	diagnoses, err := store.Diagnose(ctx, id, r.plans.Health())
	if err != nil {
		log.Debug().Str("board", store.Slug()).Str("task", id).Err(err).
			Msg("The warnings of a task could not be worked out for kanban_show")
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

// A task as kanban_show gives it, the fields it leaves empty null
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

// Ids of the tasks, an empty list for none
func ids(tasks []board.Task) []string {
	out := make([]string, len(tasks))
	for i, task := range tasks {
		out[i] = task.ID
	}
	return out
}

// Marks the task done with its handoff, the files it declares kept as attachments; the attachments the task has then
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
	metadata, err := c.metadata(false)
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
	// The task is done whatever a read of its files says now, so the copies the completion made stand for them when the read fails
	kept, err := store.Attachments(ctx, id)
	if err != nil {
		log.Debug().Str("board", store.Slug()).Str("task", id).Err(err).Msg("The attachments of a completed task could not be read")
		kept = made
	}
	return succeeded(field{"task_id", id}, field{"run_id", number(newest(ctx, store, landed))}, field{"attachments", files(kept)}), nil
}

// What a completion the board refused is told, each kind of refusal in words of its own, a task not on the board said so; any other
// error as it is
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

// Stops work on the task for the reason given, routed by the kind of wait; a goal task waits only on a parent or on a person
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
		return "", refused("reason is required — explain what input you need")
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
			"actually finished or cannot proceed for another reason, call kanban_complete instead — the completion judge will evaluate it.",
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

// Parks the task as scheduled until the time given, or until someone unblocks it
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

// Ways a time of day the until argument names may be written without its zone, read in the zone of this computer
var moments = []string{"2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02"}

// Time the until argument names, which must be still to come; zero when it is left out
func (c *call) until() (time.Time, error) {
	text := c.text("until")
	if text == "" {
		return time.Time{}, nil
	}
	at, ok := when(text)
	switch {
	case !ok:
		return time.Time{}, refused("until must be an RFC 3339 time such as 2026-12-01T09:00:00Z, or a length from now such as 2h or 3d, " +
			"not " + text)
	case !at.After(time.Now()):
		// A time gone by would wake the task on the next pass of the board, so the park would end as it began
		return time.Time{}, refused("until must be a time still to come, and " + text + " has passed. Give a later time, or a length " +
			"from now such as 2h or 3d.")
	}
	return at, nil
}

// Time the text names: an RFC 3339 time, one with no zone read in the zone of this computer, or a length from now; false for none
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

// Hands the task to review, to the reviewer named or the one whose review last sent it back, the files it declares kept as attachments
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
		return "", refused("summary is required — describe what was implemented and how it was verified so the reviewer has context")
	}
	metadata, err := c.metadata(true)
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
	// The worker's session is kept on the run it closes, as a completion keeps it
	if c.worker && c.SessionID != "" {
		if metadata == nil {
			metadata = map[string]any{}
		}
		metadata["worker_session_id"] = c.SessionID
	}
	// A profile is named in lower case, so a review given to Coder is one of coder
	reviewer := strings.ToLower(c.text("reviewer"))
	if reviewer != "" {
		if profiles := r.boards.Profiles(); !slices.Contains(profiles, reviewer) {
			return "", refused(fmt.Sprintf("reviewer profile %s is not on this computer. Profiles: %s", reviewer,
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

// Sends the task a review runs back to its implementer with the changes to make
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
		return "", refused("reason is required — describe the changes needed")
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

// Notes that the work on the task goes on, with an event of the board that carries the note; a task a worker runs now only from the
// session of its run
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
	// While a worker runs the task only the session of its run says the work goes on, so no other caller hides a worker that is stuck; the
	// beat is then guarded on that run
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
				return "", refused(fmt.Sprintf("could not heartbeat %s: a worker is running it now, and only that worker tells the board "+
					"its work goes on", id))
			}
			run = task.Run
		}
	}
	if err := store.Beat(ctx, id, run, c.kept("note"), true); err != nil {
		return "", wrapped(err, "could not heartbeat %s: %s", id)
	}
	return succeeded(field{"task_id", id}), nil
}
