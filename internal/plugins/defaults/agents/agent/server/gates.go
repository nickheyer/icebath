package server

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// runGate executes a single quality gate command in the session's working directory.
func (a *Agent) runGate(ctx context.Context, r *run, gate goalGate) (bool, int, string, error) {
	timeout := time.Duration(max(gate.Timeout, 1)) * time.Second
	ran, err := a.sessionCommand(ctx, r, gate.Command, timeout)
	switch {
	case errors.Is(err, errFolderGone):
		return false, -1, "", err
	case err != nil:
		return false, -1, "[Gate failed to run: " + terminal.RedactError(err.Error()) + "]", nil
	case ran.TimedOut:
		return false, -1, "[Gate timed out after " + strs.Span(timeout) + "]", nil
	}
	return ran.Code == 0, ran.Code, gateTail(ran.Output), nil
}

// gateTail returns the trailing gateOutputTail characters of gate output with an omission banner if truncated.
func gateTail(output string) string {
	total := utf8.RuneCountInString(output)
	if total <= gateOutputTail {
		return output
	}
	return fmt.Sprintf("[%d earlier characters omitted. Run the gate command to see the full output.]\n...", total-gateOutputTail) +
		strs.Tail(output, gateOutputTail)
}

// checkGates runs all goal quality gates in sequence and returns a continuation step for the first failure, or nil if all pass.
func (a *Agent) checkGates(ctx context.Context, r *run, g *goalState) (*goalStep, error) {
	for i := range g.Gates {
		gate := &g.Gates[i]
		passed, code, tail, err := a.runGate(ctx, r, *gate)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			step := a.haltGoal(ctx, r, g, "the quality gates could not run because the session directory is missing",
				"Goal paused. Quality gates could not run because the session directory is missing. Clear the gates with /goal gate clear, "+
					"then run /goal resume.")
			return &step, nil
		}
		gate.ExitCode, gate.Tail = &code, tail
		if passed {
			gate.Attempts = 0
			continue
		}
		gate.Attempts++
		if gate.Attempts > gate.MaxRetries {
			step := a.haltGoal(ctx, r, g, fmt.Sprintf("the quality gate %s still fails after %d attempts", gate.Command, gate.MaxRetries),
				fmt.Sprintf("Goal paused. Quality gate `%s` still fails after %d attempts (exit code %d). Fix it or remove it with "+
					"/goal gate rm %d, then run /goal resume.", gate.Command, gate.MaxRetries, code, i+1))
			return &step, nil
		}
		prompt := fill(goalContinuationGate, map[string]string{"goal": g.Goal, "command": gate.Command, "exit_code": strconv.Itoa(code),
			"attempt": strconv.Itoa(gate.Attempts), "max_retries": strconv.Itoa(gate.MaxRetries), "output": strs.Filled(tail, "(no output)")})
		if g.TurnsUsed >= g.MaxTurns {
			step := a.haltGoal(ctx, r, g, fmt.Sprintf("it used all %d turns", g.MaxTurns),
				fmt.Sprintf("Goal paused after %d of %d turns with a quality gate still failing. Use /goal resume to continue, or /goal clear "+
					"to stop.", g.TurnsUsed, g.MaxTurns))
			return &step, nil
		}
		if err := a.commitGoal(ctx, r, g); err != nil {
			return nil, err
		}
		return &goalStep{note: fmt.Sprintf("Quality gate `%s` failed (attempt %d of %d). Continuing to fix it (turn %d of %d).",
			gate.Command, gate.Attempts, gate.MaxRetries, g.TurnsUsed, g.MaxTurns), prompt: prompt}, nil
	}
	if len(g.Gates) == 0 {
		return nil, nil
	}
	return nil, a.commitGoal(ctx, r, g)
}
