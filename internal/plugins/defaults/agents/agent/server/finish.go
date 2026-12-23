package server

import (
	"cmp"
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// turnEndLogged is the activity label recorded once a turn's exit is logged.
const turnEndLogged = "turn end logged"

// logExit logs turn completion metrics and warns if a turn ended on a pending tool result without interruption.
func (a *Agent) logExit(r *run, th *turning, reason string, interrupted bool) {
	r.touch(turnEndLogged)
	// The agent has stopped moving, so the session follows the worktree its shell settled in (workdir.go).
	a.settled(r)
	limit := a.settings(r).GetInt(agentconfig.MaxTurns)
	r.mu.Lock()
	step, model, origin := r.step, r.model, r.forkTag
	r.mu.Unlock()
	// Count steps that made at least one model call, excluding the final summary call at the step limit.
	used := 0
	if th.calls > 0 {
		used = step
		if limit > 0 {
			used = min(used, limit)
		}
	}
	session := r.sessionID()
	role, tool, tooled := "none", "", 0
	if store, err := a.store(); err == nil {
		if history, err := store.Messages(context.WithoutCancel(a.ctx), session, sessions.Model); err == nil {
			role, tool, tooled = exitTail(history)
		}
	}
	line := fmt.Sprintf("Turn ended: reason=%s model=%s api_calls=%d/%s budget=%d/%s tool_turns=%d last_msg_role=%s response_len=%d session=%s",
		reason, cmp.Or(th.model, model, "none"), th.calls, exitLimit(limit), used, exitLimit(limit), tooled, role,
		utf8.RuneCountInString(th.final), cmp.Or(session, "none"))
	if origin != "" {
		line += " origin=" + origin
	}
	if role == "tool" && !interrupted {
		log.Warn().Msg("Turn ended with pending tool result (agent may appear stuck). " + line + " last_tool=" + cmp.Or(tool, "none"))
		return
	}
	log.Info().Msg(line)
}

// exitTail returns the last message role, the last called tool name if that role is "tool", and the count of tool-calling assistant turns.
func exitTail(history []*sessionsv1.Message) (role, tool string, tooled int) {
	role = "none"
	for _, m := range history {
		if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(m.GetToolCalls()) > 0 {
			tooled++
		}
	}
	if len(history) == 0 {
		return role, "", tooled
	}
	role = strings.TrimPrefix(strings.ToLower(history[len(history)-1].GetRole().String()), "role_")
	if role != "tool" {
		return role, "", tooled
	}
	for i := len(history) - 1; i >= 0; i-- {
		if calls := history[i].GetToolCalls(); history[i].GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(calls) > 0 {
			return role, calls[len(calls)-1].GetName(), tooled
		}
	}
	return role, "", tooled
}

// logBudget logs, once when the server starts, the step limit the turn loop enforces for the profile the server serves.
func (a *Agent) logBudget() {
	log.Info().Str("profile", a.config.Profile()).Str("max_turns", exitLimit(a.config.GetInt(agentconfig.MaxTurns))).Msg("Agent step budget")
}

// exitLimit formats the turn limit, returning "unlimited" for 0 or negative values.
func exitLimit(limit int) string {
	if limit <= 0 {
		return "unlimited"
	}
	return strconv.Itoa(limit)
}
