// Package turns builds reply summary lines from recorded session messages.
package turns

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/summary"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Line builds the summary line a chat app shows from a turn's messages, or returns an empty string if none is warranted.
func Line(messages []*sessionsv1.Message) string {
	if words := Words(messages); words != "" {
		return summary.Prefix + " " + words
	}
	return ""
}

// Words sums up a turn from its messages in one line, as summary.Words does, or returns an empty string if none is warranted.
func Words(messages []*sessionsv1.Message) string {
	if len(messages) == 0 {
		return ""
	}
	tally, spent := Tallied(messages)
	first, last := messages[0].GetTime(), messages[len(messages)-1].GetTime()
	if first == nil || last == nil {
		return ""
	}
	return summary.Words(last.AsTime().Sub(first.AsTime()), tally, spent)
}

// Tallied aggregates completed tool calls, token counts, costs, and the fastest service tier across messages.
func Tallied(messages []*sessionsv1.Message) (*summary.Tally, summary.Spent) {
	results := map[string]*sessionsv1.Message{}
	for _, message := range messages {
		if message.GetRole() == sessionsv1.Role_ROLE_TOOL {
			results[message.GetToolCallId()] = message
		}
	}
	tally := &summary.Tally{}
	var spent summary.Spent
	tiered := false
	for _, message := range messages {
		if message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || message.GetRemoved() {
			continue
		}
		for _, call := range message.GetToolCalls() {
			if result, ok := results[call.GetId()]; ok {
				tally.Record(tools.Shown(call).GetName(), result.GetText(), result.GetFailed())
			}
		}
		if used := message.GetSpent(); used != nil {
			spent.Tokens += used.GetInput() + used.GetCacheRead() + used.GetCacheWrite() + used.GetOutput()
			cost := used.GetActualCost()
			if cost <= 0 {
				cost = used.GetEstimatedCost()
			}
			spent.Cost += cost
			// Keep the fastest tier across replies so a slow call does not override a normal or fast one.
			if tier := used.GetTier(); !tiered || summary.Rank(tier) > summary.Rank(spent.Tier) {
				spent.Tier, tiered = tier, true
			}
		}
	}
	return tally, spent
}
