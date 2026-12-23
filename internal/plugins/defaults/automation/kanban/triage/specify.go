package triage

import (
	"cmp"
	"context"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// Specify uses the helper model to rewrite a triage task into an actionable spec and promotes it to todo (or ready if unblocked).
// Non-JSON responses are saved directly as the task body.
func (t *Triage) Specify(ctx context.Context, store *board.Store, id, author string) Outcome {
	task, reason := t.waiting(ctx, store, id)
	if reason != "" {
		return Outcome{Task: id, Reason: reason}
	}
	_, known := t.roster()
	as := pick(known, profile.Default, t.config.GetString(kanbanconfig.Planner))
	reply, reason := t.ask(ctx, as, question{task: kanbanconfig.SpecifyTask, title: "Task specs", board: store.Slug(), id: task.ID,
		display: "Specifying task " + task.ID, instructions: specifyPrompt, text: specifyAsk(fieldsOf(task)), by: task.By})
	if reason != "" {
		log.Info().Str("board", store.Slug()).Str("task", task.ID).Str("reason", reason).
			Msg("Helper model failed to specify triage task")
		return Outcome{Task: task.ID, Reason: reason}
	}
	var title, body string
	if parsed := object(reply, specifyFence()); parsed == nil {
		if reply == "" {
			return Outcome{Task: task.ID, Reason: "LLM returned an empty response"}
		}
		body = reply
	} else if title, body = written(parsed); title == "" && body == "" {
		return Outcome{Task: task.ID, Reason: "LLM response missing title and body"}
	}
	if _, err := store.Specified(ctx, task.ID, title, body, cmp.Or(strings.TrimSpace(author), as)); err != nil {
		return Outcome{Task: task.ID, Reason: failed(err, "task moved out of triage before promotion")}
	}
	return Outcome{Task: task.ID, OK: true, Reason: "specified", Title: title}
}
