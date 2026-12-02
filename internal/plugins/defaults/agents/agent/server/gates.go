package server

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Runs one gate where the session's commands run: whether it passed, its exit code, minus one for one that timed out or could not run, and
// the end of its output. A folder of the session gone from this computer is the error
func (a *Agent) runGate(ctx context.Context, r *run, gate goalGate) (bool, int, string, error) {
	timeout := time.Duration(max(gate.Timeout, 1)) * time.Second
	ran, err := a.sessionCommand(ctx, r, gate.Command, timeout)
	switch {
	case errors.Is(err, errFolderGone):
		return false, -1, "", err
	case err != nil:
		return false, -1, "[The gate could not run: " + terminal.RedactError(err.Error()) + "]", nil
	case ran.TimedOut:
		return false, -1, "[The gate timed out after " + strs.Span(timeout) + "]", nil
	}
	return ran.Code == 0, ran.Code, strs.Tail(ran.Output, gateOutputTail), nil
}

// Runs the gates of the goal where the session's commands run, once the judge found it done: the step of the first that failed, nil when
// every gate passes or there are none
func (a *Agent) checkGates(ctx context.Context, r *run, g *goalState) (*goalStep, error) {
	for i := range g.Gates {
		gate := &g.Gates[i]
		passed, code, tail, err := a.runGate(ctx, r, *gate)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			step := a.haltGoal(ctx, r, g, "the quality gates could not run, because the folder of this session is gone",
				"Goal paused. The quality gates could not run, because the folder of this session is gone. Remove the gates with /goal gate clear, "+
					"then /goal resume.")
			return &step, nil
		}
		gate.ExitCode, gate.Tail = &code, tail
		if passed {
			gate.Attempts = 0
			continue
		}
		gate.Attempts++
		if gate.Attempts > gate.MaxRetries {
			step := a.haltGoal(ctx, r, g, fmt.Sprintf("the quality gate %s still fails after %d tries", gate.Command, gate.MaxRetries),
				fmt.Sprintf("Goal paused. The quality gate `%s` still fails after %d tries, with exit code %d. Fix it yourself or remove it with "+
					"/goal gate rm %d, then /goal resume.", gate.Command, gate.MaxRetries, code, i+1))
			return &step, nil
		}
		prompt := fill(goalContinuationGate, map[string]string{"goal": g.Goal, "command": gate.Command, "exit_code": strconv.Itoa(code),
			"attempt": strconv.Itoa(gate.Attempts), "max_retries": strconv.Itoa(gate.MaxRetries), "output": strs.Filled(tail, "(no output)")})
		if g.TurnsUsed >= g.MaxTurns {
			step := a.haltGoal(ctx, r, g, fmt.Sprintf("it used all %d turns", g.MaxTurns),
				fmt.Sprintf("Goal paused after %d of %d turns, with a quality gate still failing. Use /goal resume to go on, or /goal clear "+
					"to stop.", g.TurnsUsed, g.MaxTurns))
			return &step, nil
		}
		if err := a.commitGoal(ctx, r, g); err != nil {
			return nil, err
		}
		return &goalStep{note: fmt.Sprintf("The quality gate `%s` failed, try %d of %d. The agent goes on to fix it, turn %d of %d.",
			gate.Command, gate.Attempts, gate.MaxRetries, g.TurnsUsed, g.MaxTurns), prompt: prompt}, nil
	}
	if len(g.Gates) == 0 {
		return nil, nil
	}
	return nil, a.commitGoal(ctx, r, g)
}
