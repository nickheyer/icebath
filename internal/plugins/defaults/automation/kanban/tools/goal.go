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

// What the hand-off of a goal task is told when the judge rules its goal not met yet, and when it rules the goal can't be met, by tool; the
// judge's reason and the task's id filled in for {reason} and {tid}
var rejections = map[string]struct{ open, blocked string }{
	"kanban_complete": {
		open: "Goal completion rejected by judge: {reason}. To proceed, either: (1) provide explicit acceptance evidence in your summary " +
			"matching the task's criteria, or (2) create continuation tasks with parents=[{tid}] and keep this task alive.",
		blocked: "Goal completion rejected: judge ruled the goal unachievable — {reason}. The task will NOT complete silently. Record the " +
			"block with kanban_block (kind needs_input) and say what a person should change in the task.",
	},
	"kanban_request_review": {
		open: "Goal review handoff rejected by judge: {reason}. Provide acceptance evidence matching the card before requesting review.",
		blocked: "Goal review handoff rejected: judge ruled the goal unachievable — {reason}. Record the block with kanban_block instead " +
			"of requesting review.",
	},
}

// Refusal of the hand-off of a goal task whose goal the judge does not rule met by the evidence, on the settings and the session of the
// call. nil for a task worked in no goal loop, for a goal ruled met, and when no judge could rule, which lets the hand-off through
func (r registrant) gate(ctx context.Context, c *call, task board.Task, evidence string) error {
	words, ok := rejections[c.tool]
	if !task.Goal || !ok {
		return nil
	}
	verdict, err := r.host.Judge(ctx, c.Env.Config, c.SessionID, strings.TrimSpace(task.Title+"\n\n"+task.Body), strings.TrimSpace(evidence))
	switch {
	case errors.Is(err, runner.ErrNoJudge):
		log.Warn().Str("tool", c.tool).Str("task", task.ID).
			Msg("No goal judge is available here, so a goal task's handoff is accepted without a verdict")
		return nil
	case err != nil:
		log.Warn().Str("tool", c.tool).Str("task", task.ID).Err(err).
			Msg("The goal judge could not rule on a hand-off, so it goes through unjudged")
		return nil
	case verdict.Done:
		return nil
	}
	text := words.open
	if verdict.Blocked {
		text = words.blocked
	}
	reason := cmp.Or(strings.TrimSuffix(strings.TrimSpace(verdict.Reason), "."), "the judge did not give a reason")
	return refused(strings.NewReplacer("{reason}", reason, "{tid}", task.ID).Replace(text))
}
