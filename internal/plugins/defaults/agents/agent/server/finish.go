package server

import (
	"cmp"
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// What the activity of a run says once its turn logged why it ended
const turnEndLogged = "turn end logged"

// logExit logs why the turn ended, for every turn: the reason, the model, the model calls and steps against the step limit, the replies of
// the session that called tools, the role of its last message, the length of the reply and the session, and the extension fork a fork's
// turn runs as. A turn that ends on a tool result while nobody stopped it is a warning naming the last tool, as the agent may look stuck
// then. The run's activity is stamped first, so a stall after the turn's end is measured from it and named by it
func (a *Agent) logExit(r *run, th *turning, reason string, interrupted bool) {
	r.touch(turnEndLogged)
	limit := a.settings(r).GetInt(agentconfig.MaxTurns)
	r.mu.Lock()
	step, model, origin := r.step, r.model, r.forkTag
	r.mu.Unlock()
	// A step counts against the limit once the turn made a model call in it, the summary asked for at the limit never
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

// What the end of a turn reads of the session's history: the role of its last message, the last tool the newest reply that called tools
// called when that message is a tool result, and how many replies called tools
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

// A limit as the exit line writes it, unlimited for 0
func exitLimit(limit int) string {
	if limit <= 0 {
		return "unlimited"
	}
	return strconv.Itoa(limit)
}
