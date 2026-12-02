package server

import (
	"context"
	"strings"

	agentsummary "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/summary"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/summary/turns"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Adds what one of the session's own model calls took, its tokens and their cost, to what the next reply of the agent carries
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
	// The fastest tier any of the calls ran at, a slow call never taking the place of one at the usual tier or a faster one
	if first || agentsummary.Rank(row.GetTier()) > agentsummary.Rank(r.owing.Tier) {
		r.owing.Tier = row.GetTier()
	}
}

// Gives a reply of the agent about to be stored what the model calls that led to it took, since the reply stored before it, r.mu held;
// nothing for any other message, or for a reply no model call led to
func (r *run) charged(message *sessionsv1.Message) {
	if message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || message.Spent != nil || r.owing == nil {
		return
	}
	message.Spent, r.owing = r.owing, nil
}

// The line closing the reply that just ended in the session, for a chat app that shows it: read from the transcript, from the person's
// message the reply answers on; empty when it gets none or the transcript can't be read
func (a *Agent) closingLine(ctx context.Context, session string) string {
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
			return turns.Line(messages[i:])
		}
	}
	return ""
}
