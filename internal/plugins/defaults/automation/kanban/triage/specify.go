package triage

import (
	"cmp"
	"context"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Has the helper model of task specs write up the triage task as a spec a worker picks up, then moves it to todo with its new title and
// body, on as its parents allow, the author named as who did. A reply that holds no JSON is taken as the body whole. The helper session
// runs as the planner profile of the settings, otherwise the default, which is also the author when none is given
func (t *Triage) Specify(ctx context.Context, store *board.Store, id, author string) Outcome {
	task, reason := t.waiting(ctx, store, id)
	if reason != "" {
		return Outcome{Task: id, Reason: reason}
	}
	_, known := t.roster()
	as := pick(known, profile.Default, t.config.GetString(kanbanconfig.Planner))
	reply, reason := t.ask(ctx, as, question{task: kanbanconfig.SpecifyTask, title: "Task specs", board: store.Slug(), id: task.ID,
		display: "Writing up task " + task.ID, instructions: specifyPrompt, text: specifyAsk(fieldsOf(task))})
	if reason != "" {
		log.Info().Str("board", store.Slug()).Str("task", task.ID).Str("reason", reason).
			Msg("The helper model did not write up a triage task")
		return Outcome{Task: task.ID, Reason: reason}
	}
	var title, body string
	if parsed := object(reply, specifyFence); parsed == nil {
		if reply == "" {
			return Outcome{Task: task.ID, Reason: "LLM returned an empty response"}
		}
		body = reply
	} else if title, body = written(parsed); title == "" && body == "" {
		return Outcome{Task: task.ID, Reason: "LLM response missing title and body"}
	}
	title, body = strs.Head(title, titleLimit), clamp(body, bodyLimit)
	if _, err := store.Specified(ctx, task.ID, title, body, cmp.Or(strings.TrimSpace(author), as)); err != nil {
		return Outcome{Task: task.ID, Reason: failed(err, "task moved out of triage before promotion")}
	}
	return Outcome{Task: task.ID, OK: true, Reason: "specified", Title: title}
}
