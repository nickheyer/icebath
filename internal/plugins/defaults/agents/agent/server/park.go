package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Whether the goal has a barrier set, met or not
func (g *goalState) parked() bool {
	return g.WaitPID != 0 || g.WaitProcess != "" || !g.WaitUntil.IsZero()
}

func (g *goalState) clearWait() {
	g.WaitPID, g.WaitProcess, g.WaitUntil, g.WaitDelegations, g.WaitReason, g.WaitSince = 0, "", time.Time{}, 0, "", time.Time{}
}

// Longest a look at whether a process runs takes on the backend the session's commands run on
const pidCheck = 10 * time.Second

// Whether the program of the pid on this computer is there, such as a background process of a session, signal zero asking without
// sending anything
func processAlive(pid int) bool {
	return !proc.Gone(pid)
}

// Whether the process of the pid runs where the session's commands run: on this computer for a session whose commands run here, otherwise
// asked of the container or machine they run on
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

// The background process of the session running as the pid where its commands run, by the id its record has. Empty when none of them is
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

// Whether the background process is still running and its watch patterns have not matched
func (a *Agent) processWaiting(settings *config.Config, session, id string) bool {
	if a.terminal == nil || a.terminal.Jobs == nil || id == "" {
		return false
	}
	report := a.terminal.Jobs.Poll(settings, session, id)
	if report == nil || report.Status != "running" {
		return false
	}
	return report.WatchHit == nil || !*report.WatchHit
}

// Whether the goal still waits on its barrier. A barrier that lifted, or that held past the longest wait, is cleared on the way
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
		log.Info().Str("session", r.sessionID()).Msg("A goal's wait lasted too long, judging again")
		still = false
	}
	if !still {
		g.clearWait()
	}
	return still
}

// What a parked goal waits on, in words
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

// Parks the session's goal until the process of the pid exits where the session's commands run, for the reason given: one of its
// background processes is waited on by its record, so a watch pattern that fires ends the wait too
func (a *Agent) WaitGoal(ctx context.Context, id string, pid int, reason string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	process := a.processOf(r, pid)
	if process == "" && !a.pidAlive(ctx, r, pid) {
		return "", fmt.Errorf("No process %d runs where this session's commands run.", pid)
	}
	r.goalMu.Lock()
	defer r.goalMu.Unlock()
	g, err := a.loadGoal(ctx, r.sessionID())
	if err != nil {
		return "", err
	}
	if g == nil || g.Status != agentconfig.GoalActive {
		return "", errors.New("No goal is active, so there is nothing to park.")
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
	return fmt.Sprintf("The goal waits on process %d. The agent continues when it ends, or now with /goal unwait.", pid), nil
}

// Has the agent go on toward the session's parked goal now, without waiting on what it was parked on
func (a *Agent) unwaitGoal(ctx context.Context, r *run) (string, goalNext, error) {
	return a.changeGoal(ctx, r, func(g *goalState) (string, goalNext, error) {
		if !g.parked() {
			return "The goal waits on nothing.", goalNext{}, nil
		}
		g.clearWait()
		return "The goal no longer waits, so the agent goes on toward it.", goalNext{prompt: goalPrompt(g)}, nil
	})
}

// Parks the goal on what the judge's wait names, a pid of one of the session's background processes waited on by its record. false when
// the wait can't be seen to lift, such as a pid that runs nowhere the session's commands run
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
				Msg("The goal judge named a process that runs nowhere the session's commands run; continuing")
			g.clearWait()
			return goalStep{}, false
		}
		g.WaitPID = judged.pid
	default:
		// A pause holds the longest wait at most, after which the judge looks again
		g.WaitUntil = time.Now().Add(min(time.Duration(judged.seconds)*time.Second, goalBarrierLongest))
		g.WaitDelegations = a.async.liveFor(r.sessionID())
	}
	if err := a.commitGoal(ctx, r, g); err != nil {
		if errors.Is(err, errGoalChanged) {
			return goalStep{}, true
		}
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not keep the parked goal")
		return goalStep{note: goalNotKept(err)}, true
	}
	a.watchGoal(r)
	return goalStep{note: "The goal waits on " + goalWaitWords(g) + ". The agent continues after that."}, true
}

// Watches the session's parked goal and has the agent go on once its barrier lifts, while this process holds the session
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

// Whether the watch of the parked goal is over: the goal no longer waits, and when its barrier lifted the agent was sent on toward it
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
		log.Warn().Str("session", r.sessionID()).Err(saved).Msg("Could not keep the goal whose wait ended")
		r.mu.Lock()
		a.notify(r, goalNotKept(saved))
		r.mu.Unlock()
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a.notify(r, "The wait is over, so the agent goes on toward the goal.")
	a.continueGoal(r, goalPrompt(g))
	return true
}
