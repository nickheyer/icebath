package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// parked reports whether the goal has an active wait condition.
func (g *goalState) parked() bool {
	return g.WaitPID != 0 || g.WaitProcess != "" || !g.WaitUntil.IsZero()
}

func (g *goalState) clearWait() {
	g.WaitPID, g.WaitProcess, g.WaitUntil, g.WaitDelegations, g.WaitReason, g.WaitSince = 0, "", time.Time{}, 0, "", time.Time{}
}

// pidCheck bounds how long a remote process liveness check may take.
const pidCheck = 10 * time.Second

// processAlive reports whether pid exists on the local host.
func processAlive(pid int) bool {
	return !proc.Gone(pid)
}

// pidAlive reports whether pid is running on the session's execution environment.
func (a *Agent) pidAlive(ctx context.Context, r *run, pid int) bool {
	if pid <= 0 {
		return false
	}
	if a.terminal == nil {
		return processAlive(pid)
	}
	if backend, err := a.terminal.Configured(a.settings(r)); err != nil || !backend.Container && !backend.Remote {
		return processAlive(pid)
	}
	ran, err := a.sessionCommand(ctx, r, fmt.Sprintf("kill -0 %d", pid), pidCheck)
	return err == nil && !ran.TimedOut && ran.Code == 0
}

// processOf returns the background job ID for pid if running, or empty.
func (a *Agent) processOf(r *run, pid int) string {
	if a.terminal == nil || a.terminal.Jobs == nil || pid <= 0 {
		return ""
	}
	for _, p := range a.terminal.Jobs.List(a.settings(r), r.sessionID(), false) {
		if p.Pid == pid && p.Status == "running" && p.SessionID != "" {
			return p.SessionID
		}
	}
	return ""
}

// processWaiting reports whether a background job is still running without a watch-pattern hit.
func (a *Agent) processWaiting(settings *config.Config, session, id string) bool {
	if a.terminal == nil || a.terminal.Jobs == nil || id == "" {
		return false
	}
	// Waiting asks without polling, which would mark the exit seen and hide the job's result from the unread list.
	return a.terminal.Jobs.Waiting(settings, session, id)
}

// goalWaiting reports whether the goal's wait condition is still active, clearing expired or met conditions.
func (a *Agent) goalWaiting(r *run, g *goalState) bool {
	if g == nil || !g.parked() {
		return false
	}
	still := false
	switch {
	case g.WaitProcess != "":
		still = a.processWaiting(a.settings(r), r.sessionID(), g.WaitProcess)
	case g.WaitPID != 0:
		still = a.pidAlive(a.ctx, r, g.WaitPID)
	default:
		still = time.Now().Before(g.WaitUntil)
		if still && g.WaitDelegations > 0 && a.async.liveFor(r.sessionID()) < g.WaitDelegations {
			still = false
		}
	}
	if still && g.WaitUntil.IsZero() && !g.WaitSince.IsZero() && time.Since(g.WaitSince) > goalBarrierLongest {
		log.Info().Str("session", r.sessionID()).Msg("Goal wait timed out, so the goal is evaluated again")
		still = false
	}
	if !still {
		g.clearWait()
	}
	return still
}

// goalWaitWords renders the active wait condition for user display.
func goalWaitWords(g *goalState) string {
	target := ""
	switch {
	case g.WaitProcess != "":
		target = "the background process " + g.WaitProcess
	case g.WaitPID != 0:
		target = fmt.Sprintf("process %d", g.WaitPID)
	case !g.WaitUntil.IsZero():
		target = "a pause until " + g.WaitUntil.Local().Format("15:04")
	}
	if g.WaitReason != "" {
		target += ", " + strings.TrimSuffix(g.WaitReason, ".")
	}
	return target
}

// WaitGoal parks the active goal until pid exits (or a matching background job triggers a watch pattern).
func (a *Agent) WaitGoal(ctx context.Context, id string, pid int, reason string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	process := a.processOf(r, pid)
	if process == "" && !a.pidAlive(ctx, r, pid) {
		return "", fmt.Errorf("Process %d is not running in this session's environment.", pid)
	}
	r.goalMu.Lock()
	defer r.goalMu.Unlock()
	g, err := a.loadGoal(ctx, r.sessionID())
	if err != nil {
		return "", err
	}
	if g == nil || g.Status != agentconfig.GoalActive {
		return "", errors.New("No goal is active to park.")
	}
	g.clearWait()
	g.WaitReason, g.WaitSince = strings.TrimSpace(reason), time.Now()
	if process != "" {
		g.WaitProcess = process
	} else {
		g.WaitPID = pid
	}
	if err := a.saveGoal(ctx, r, g); err != nil {
		return "", err
	}
	a.watchGoal(r)
	return fmt.Sprintf("The agent will resume the goal when process %d exits. Use /goal unwait to resume now.", pid), nil
}

// unwaitGoal resumes a parked goal immediately without waiting for its condition.
func (a *Agent) unwaitGoal(ctx context.Context, r *run) (string, goalNext, error) {
	return a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		if !g.parked() {
			return "The goal isn't waiting for a process.", goalNext{}, nil
		}
		g.clearWait()
		return "The agent is resuming work on the goal.", goalNext{prompt: goalPrompt(g), by: g.By}, nil
	})
}

// parkGoal applies a judge-requested wait condition to the goal, returning false if the target process is not running.
func (a *Agent) parkGoal(ctx context.Context, r *run, g *goalState, judged judgement) (goalStep, bool) {
	g.clearWait()
	g.WaitReason, g.WaitSince = strings.TrimSuffix(judged.reason, "."), time.Now()
	switch {
	case judged.process != "":
		g.WaitProcess = judged.process
	case judged.pid > 0:
		if process := a.processOf(r, judged.pid); process != "" {
			g.WaitProcess = process
			break
		}
		if !a.pidAlive(ctx, r, judged.pid) {
			log.Info().Str("session", r.sessionID()).Int("pid", judged.pid).
				Msg("Goal judge specified a process that is not running, so the goal continues")
			g.clearWait()
			return goalStep{}, false
		}
		g.WaitPID = judged.pid
	default:
		// Cap timed waits at goalBarrierLongest before re-evaluating.
		g.WaitUntil = time.Now().Add(min(time.Duration(judged.seconds)*time.Second, goalBarrierLongest))
		g.WaitDelegations = a.async.liveFor(r.sessionID())
	}
	if err := a.commitGoal(ctx, r, g); err != nil {
		if errors.Is(err, errGoalChanged) {
			return goalStep{}, true
		}
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to save parked goal")
		return goalStep{note: goalNotKept(err)}, true
	}
	a.watchGoal(r)
	return goalStep{note: "The goal waits on " + goalWaitWords(g) + ". The agent continues after that."}, true
}

// watchGoal polls a parked goal's wait condition and resumes work once it clears.
func (a *Agent) watchGoal(r *run) {
	r.mu.Lock()
	if r.goalWatch {
		r.mu.Unlock()
		return
	}
	r.goalWatch = true
	r.mu.Unlock()
	started := a.aside(func() {
		defer func() {
			r.mu.Lock()
			r.goalWatch = false
			r.mu.Unlock()
		}()
		ticker := time.NewTicker(goalBarrierPoll)
		defer ticker.Stop()
		for {
			select {
			case <-a.ctx.Done():
				return
			case <-ticker.C:
			}
			if !a.holds(r) {
				return
			}
			if done := a.barrierLifted(r); done {
				return
			}
		}
	})
	if !started {
		r.mu.Lock()
		r.goalWatch = false
		r.mu.Unlock()
	}
}

// barrierLifted checks a parked goal's wait condition and resumes the goal if cleared.
func (a *Agent) barrierLifted(r *run) bool {
	r.goalMu.Lock()
	g, err := a.loadGoal(a.ctx, r.sessionID())
	if err != nil || g == nil || g.Status != agentconfig.GoalActive || !g.parked() {
		r.goalMu.Unlock()
		return true
	}
	if a.goalWaiting(r, g) {
		r.goalMu.Unlock()
		return false
	}
	saved := a.saveGoal(a.ctx, r, g)
	r.goalMu.Unlock()
	if saved != nil {
		log.Warn().Str("session", r.sessionID()).Err(saved).Msg("Failed to save goal after wait ended")
		r.mu.Lock()
		a.warned(r, goalNotKept(saved))
		r.mu.Unlock()
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a.notify(r, "The wait is over, so the agent is resuming work on the goal.")
	a.continueGoal(r, g.By, goalPrompt(g))
	return true
}
