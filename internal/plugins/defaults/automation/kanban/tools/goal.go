package tools

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// rejection returns the goal-judge rejection templates for a handoff tool, for a goal still open and for one ruled unachievable. ok is
// false unless tool hands off a task. {reason} and {tid} are replaced before returning to the caller.
func rejection(tool string) (open, blocked string, ok bool) {
	switch tool {
	case "kanban_complete":
		return "Goal completion rejected by judge: {reason}. To proceed, either: (1) provide explicit acceptance evidence in your summary " +
				"matching the task's criteria, or (2) create continuation tasks with parents=[{tid}] and keep this task alive.",
			"Goal completion rejected: judge ruled the goal unachievable: {reason}. The task will NOT complete silently. Record the " +
				"block with kanban_block (kind needs_input) and explain what a human should change in the task.", true
	case "kanban_request_review":
		return "Goal review handoff rejected by judge: {reason}. Provide acceptance evidence matching the card before requesting review.",
			"Goal review handoff rejected: judge ruled the goal unachievable: {reason}. Record the block with kanban_block instead " +
				"of requesting review.", true
	}
	return "", "", false
}

// gate evaluates a goal-mode handoff with the goal judge, returning a refusal if the goal is not yet met or unachievable.
func (r registrant) gate(ctx context.Context, c *call, task board.Task, evidence string) error {
	open, blocked, ok := rejection(c.tool)
	if !task.Goal || !ok {
		return nil
	}
	verdict, err := r.host.Judge(ctx, c.Env.Config, c.SessionID, strings.TrimSpace(task.Title+"\n\n"+task.Body), strings.TrimSpace(evidence))
	switch {
	case errors.Is(err, runner.ErrNoJudge):
		log.Warn().Str("tool", c.tool).Str("task", task.ID).
			Msg("No goal judge available, accepting goal task handoff without a verdict")
		return nil
	case err != nil:
		log.Warn().Str("tool", c.tool).Str("task", task.ID).Err(err).
			Msg("Goal judge failed, accepting goal task handoff unjudged")
		return nil
	case verdict.Done:
		return nil
	}
	text := open
	if verdict.Blocked {
		text = blocked
	}
	reason := cmp.Or(strings.TrimSuffix(strings.TrimSpace(verdict.Reason), "."), "the judge did not provide a reason")
	return refused(strings.NewReplacer("{reason}", reason, "{tid}", task.ID).Replace(text))
}
