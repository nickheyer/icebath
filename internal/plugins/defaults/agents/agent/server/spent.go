package server

import (
	"context"
	"strings"

	agentsummary "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/summary"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/summary/turns"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// charge accumulates token usage and cost for the next stored assistant reply.
func (r *run) charge(row *sessionsv1.Usage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	first := r.owing == nil
	if first {
		r.owing = &sessionsv1.Usage{}
	}
	r.owing.Input += row.GetInput()
	r.owing.Output += row.GetOutput()
	r.owing.CacheRead += row.GetCacheRead()
	r.owing.CacheWrite += row.GetCacheWrite()
	r.owing.Reasoning += row.GetReasoning()
	r.owing.ApiCalls += row.GetApiCalls()
	r.owing.EstimatedCost += row.GetEstimatedCost()
	r.owing.ActualCost += row.GetActualCost()
	if row.GetCostStatus() != "" {
		r.owing.CostStatus, r.owing.CostSource, r.owing.PricingVersion = row.GetCostStatus(), row.GetCostSource(), row.GetPricingVersion()
	}
	// Retain the highest-ranked speed tier across calls in the turn.
	if first || agentsummary.Rank(row.GetTier()) > agentsummary.Rank(r.owing.Tier) {
		r.owing.Tier = row.GetTier()
	}
}

// charged attaches accumulated usage to an assistant reply being persisted and resets r.owing (r.mu held).
func (r *run) charged(message *sessionsv1.Message) {
	if message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || message.Spent != nil || r.owing == nil {
		return
	}
	message.Spent, r.owing = r.owing, nil
}

// closingLine builds the reply-summary footer line a chat app shows from the latest visible user turn.
func (a *Agent) closingLine(ctx context.Context, session string) string {
	if words := a.turnWords(ctx, session); words != "" {
		return agentsummary.Prefix + " " + words
	}
	return ""
}

// turnWords sums up the latest visible user turn of session in one line (TurnBoundary.summary), or returns an empty string when the
// turn is too short and quiet to sum up or the transcript cannot be read.
func (a *Agent) turnWords(ctx context.Context, session string) string {
	store, err := a.store()
	if err != nil {
		return ""
	}
	messages, err := store.Messages(ctx, session, sessions.Display)
	if err != nil {
		return ""
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if message := messages[i]; message.GetRole() == sessionsv1.Role_ROLE_USER && message.GetDisplay() != "hidden" &&
			strings.TrimSpace(message.GetText()) != "" {
			return turns.Words(messages[i:])
		}
	}
	return ""
}
