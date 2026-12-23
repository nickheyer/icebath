package contexts

import (
	"slices"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Counter counts tokens for a model using its own tokenizer when available, returning whether the count is exact or estimated.
type Counter interface {
	// Text returns the token count for raw text.
	Text(text string) (int, bool)
	// Messages returns the token count for messages formatted with chat framing, image token cost, and aligned replayed reasoning tokens.
	// When replayed is nil, only the newest assistant reply's reasoning is counted.
	Messages(messages []*sessionsv1.Message, image int, replayed []int) (int, bool)
	// Request returns the token count for a complete request including system prompt, messages, and tool definitions.
	Request(system string, messages []*sessionsv1.Message, definitions []map[string]any, image int, replayed []int) (int, bool)
	// By returns the tokenizer identifier (such as a Hugging Face repo or tiktoken encoding), or "" when estimating.
	By() string
}

// Count returns the token count for messages via counter when exact, falling back to Estimate, and reports whether counter was exact.
func Count(counter Counter, messages []*sessionsv1.Message, image int, replayed []int) (int, bool) {
	if len(replayed) != len(messages) {
		replayed = nil
	}
	if counter != nil {
		if n, exact := counter.Messages(messages, image, replayed); exact {
			return n, true
		}
	}
	return Estimate(messages, image, replayed), false
}

// Unreasoned strips Reasoning from the newest assistant reply when replayed reasoning token counts are provided separately.
// Returns messages unchanged when replayed has a different length or no assistant reply has reasoning.
func Unreasoned(messages []*sessionsv1.Message, replayed []int) []*sessionsv1.Message {
	if replayed == nil || len(replayed) != len(messages) {
		return messages
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
			continue
		}
		if messages[i].GetReasoning() == "" {
			return messages
		}
		out := slices.Clone(messages)
		out[i] = Copy(messages[i])
		out[i].Reasoning = ""
		return out
	}
	return messages
}

// Counted computes total prompt tokens using the anchor count plus Count over appended messages, reporting match and estimation status.
func (a *Anchor) Counted(messages []*sessionsv1.Message, counter Counter, image int, replayed []int) (int, bool, bool) {
	start, ok := a.since(messages)
	if !ok {
		return 0, false, false
	}
	delta := messages[start:]
	if len(delta) == 0 {
		return a.Prompt + a.Completion, true, false
	}
	if len(replayed) == len(messages) {
		replayed = replayed[start:]
	} else {
		replayed = nil
	}
	n, exact := Count(counter, delta, image, replayed)
	return a.Prompt + a.Completion + n, true, !exact
}
