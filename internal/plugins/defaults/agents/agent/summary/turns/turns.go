// The line that closes a reply, read from the messages of its turn as the transcript keeps them, for the terminal app and the chat apps
package turns

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/summary"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The line closing the turn whose messages these are, the user's message first: each tool call that ended counted by its result, a call
// through tool search as the tool it ran, the time from the first message to the last, and the tokens and the cost the replies carry;
// empty for a turn that gets none
func Line(messages []*sessionsv1.Message) string {
	if len(messages) == 0 {
		return ""
	}
	tally, spent := Tallied(messages)
	first, last := messages[0].GetTime(), messages[len(messages)-1].GetTime()
	if first == nil || last == nil {
		return ""
	}
	return summary.Line(last.AsTime().Sub(first.AsTime()), tally, spent)
}

// Tallied counts the tool calls in the messages and the cost of their model calls, as the line closing a reply counts them: each call
// that ended with a result, a call through tool search as the tool it ran, and the tokens and cost in the replies, using the provider's
// cost when the provider reported a cost. The messages can be one turn or a full session.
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
			// The fastest tier any of the calls ran at: the first reply's, and only a faster one after it, so a slow reply never takes the place
			// of one at the usual tier or a faster one
			if tier := used.GetTier(); !tiered || summary.Rank(tier) > summary.Rank(spent.Tier) {
				spent.Tier, tiered = tier, true
			}
		}
	}
	return tally, spent
}
