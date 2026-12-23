package slash

import (
	"cmp"
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// viewCommands are the commands that open a view the agent itself owns.
type viewCommands struct {
	agent Agent
}

func (c viewCommands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		slash.View("goals", "[all]", "View active and past standing goals across sessions", c.goals),
	}
}

func (c viewCommands) goals(ctx context.Context, call *slash.Call) (string, error) {
	all := strings.EqualFold(strings.TrimSpace(call.Argument), "all")
	listed, err := c.agent.Goals(ctx, call.Config.Profile(), all)
	if err != nil {
		return "", err
	}
	if len(listed) == 0 {
		if all {
			return "No goals recorded for this profile. Use /goal <task> in a session to start a goal.", nil
		}
		return "No active goals for this profile. Use /goals all to include finished goals, or /goal <task> to start a goal.", nil
	}
	var out strings.Builder
	fmt.Fprintf(&out, "**%s**\n", strs.Count(len(listed), "goal"))
	for _, goal := range listed {
		out.WriteString(formatGoalLine(goal))
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

func formatGoalLine(goal *agentv1.Goal) string {
	title := cmp.Or(strings.TrimSpace(goal.GetSessionTitle()), goal.GetSessionId())
	text := strs.Line(goal.GetText())
	status := cmp.Or(goal.GetStatus(), agentconfig.GoalActive)
	if goal.GetWaiting() != "" {
		status = "waiting (" + goal.GetWaiting() + ")"
	}
	turns := strconv.Itoa(int(goal.GetTurnsUsed()))
	if goal.GetMaxTurns() > 0 {
		turns += "/" + strconv.Itoa(int(goal.GetMaxTurns()))
	}
	return fmt.Sprintf("- **%s** [%s, turns %s]: %s\n", title, status, turns, text)
}
