package tools

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// Goal-judge rejection templates keyed by handoff tool; {reason} and {tid} are replaced before returning to the caller.
var rejections = map[string]struct{ open, blocked string }{
	"kanban_complete": {
		open: "Goal completion rejected by judge: {reason}. To proceed, either: (1) provide explicit acceptance evidence in your summary " +
			"matching the task's criteria, or (2) create continuation tasks with parents=[{tid}] and keep this task alive.",
		blocked: "Goal completion rejected: judge ruled the goal unachievable: {reason}. The task will NOT complete silently. Record the " +
			"block with kanban_block (kind needs_input) and explain what a human should change in the task.",
	},
	"kanban_request_review": {
		open: "Goal review handoff rejected by judge: {reason}. Provide acceptance evidence matching the card before requesting review.",
		blocked: "Goal review handoff rejected: judge ruled the goal unachievable: {reason}. Record the block with kanban_block instead " +
			"of requesting review.",
	},
}

// gate evaluates a goal-mode handoff with the goal judge, returning a refusal if the goal is not yet met or unachievable.
func (r registrant) gate(ctx context.Context, c *call, task board.Task, evidence string) error {
	words, ok := rejections[c.tool]
	if !task.Goal || !ok {
		return nil
	}
	verdict, err := r.host.Judge(ctx, c.Env.Config, c.SessionID, strings.TrimSpace(task.Title+"\n\n"+task.Body), strings.TrimSpace(evidence))
	switch {
	case errors.Is(err, runner.ErrNoJudge):
		log.Warn().Str("tool", c.tool).Str("task", task.ID).
			Msg("No goal judge available; accepting goal task handoff without a verdict")
		return nil
	case err != nil:
		log.Warn().Str("tool", c.tool).Str("task", task.ID).Err(err).
			Msg("Goal judge failed; accepting goal task handoff unjudged")
		return nil
	case verdict.Done:
		return nil
	}
	text := words.open
	if verdict.Blocked {
		text = words.blocked
	}
	reason := cmp.Or(strings.TrimSuffix(strings.TrimSpace(verdict.Reason), "."), "the judge did not provide a reason")
	return refused(strings.NewReplacer("{reason}", reason, "{tid}", task.ID).Replace(text))
}
