package server

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// runGate executes a single quality gate command in the session's working directory. A gate whose frozen paths changed since it was
// added is not run, since whatever it printed would judge a check the agent rewrote. A gate that passes is checked again afterwards,
// which catches a frozen path left changed by the time the command exits (frozen.go).
func (a *Agent) runGate(ctx context.Context, r *run, gate goalGate) (passed bool, code int, tail string, changed []string, err error) {
	if changed = a.changedFrozen(ctx, r, gate); len(changed) > 0 {
		return false, -1, "[Gate not run: frozen paths changed since the gate was added: " + strings.Join(changed, ", ") + ". Restore them " +
			"exactly, for example with git checkout -- <path>. This gate cannot pass while a file it freezes differs. Fix the code under " +
			"test, not the check.]", changed, nil
	}
	timeout := time.Duration(max(gate.Timeout, 1)) * time.Second
	ran, err := a.sessionCommandWith(ctx, r, gate.Command, timeout, frozenEnv(ctx, gate))
	if err == nil && !ran.TimedOut && ran.Code == 0 {
		if changed = a.changedFrozen(ctx, r, gate); len(changed) > 0 {
			return false, -1, "[Gate result discarded: frozen paths changed while it ran: " + strings.Join(changed, ", ") + ". Restore them " +
				"exactly and stop anything that rewrites them.]", changed, nil
		}
	}
	switch {
	case errors.Is(err, errFolderGone):
		return false, -1, "", nil, err
	case err != nil:
		return false, -1, "[Gate failed to run: " + terminal.RedactError(err.Error()) + "]", nil, nil
	case ran.TimedOut:
		return false, -1, "[Gate timed out after " + strs.Span(timeout) + "]", nil, nil
	}
	return ran.Code == 0, ran.Code, gateTail(ran.Output), nil, nil
}

// gateFailure says how a gate failed: the frozen paths that changed, or its exit code.
func gateFailure(code int, changed []string) string {
	if len(changed) > 0 {
		return "frozen paths changed: " + strings.Join(changed, ", ")
	}
	return "exit code " + strconv.Itoa(code)
}

// gateTail returns the trailing gateOutputTail characters of gate output, led by a note of what was omitted if truncated.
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
		passed, code, tail, changed, err := a.runGate(ctx, r, *gate)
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
				fmt.Sprintf("Goal paused. Quality gate `%s` still fails after %d attempts (%s). Fix it or remove it with "+
					"/goal gate rm %d, then run /goal resume.", gate.Command, gate.MaxRetries, gateFailure(code, changed), i+1))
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
		return &goalStep{note: fmt.Sprintf("Quality gate `%s` failed (%s, attempt %d of %d). Continuing to fix it (turn %d of %d).",
			gate.Command, gateFailure(code, changed), gate.Attempts, gate.MaxRetries, g.TurnsUsed, g.MaxTurns), prompt: prompt}, nil
	}
	if len(g.Gates) == 0 {
		return nil, nil
	}
	return nil, a.commitGoal(ctx, r, g)
}
