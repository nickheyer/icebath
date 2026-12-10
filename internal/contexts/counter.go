package contexts

import (
	"slices"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Counter counts tokens for the session's model with the model's own tokenizer, when the tokenizers host provides a tokenizer for the
// route. Each count reports whether the tokenizer made it or it is this package's estimate.
type Counter interface {
	// Tokens of a text as the model reads it inside a message
	Text(text string) (int, bool)
	// Tokens of messages as the provider is sent them, the framing of the model's chat format with them, each picture at the image price
	// and the reasoning they replay as replayed gives it, aligned with the messages; nil counts the reasoning of the newest reply as the
	// chat format frames it
	Messages(messages []*sessionsv1.Message, image int, replayed []int) (int, bool)
	// Tokens of a whole request: the system prompt, the messages priced as Messages prices them, and the tool definitions
	Request(system string, messages []*sessionsv1.Message, definitions []map[string]any, image int, replayed []int) (int, bool)
	// By returns the tokenizer that counts for the model, such as a Hugging Face repository (owner/name) or a tiktoken encoding. It is
	// empty while its counts are estimated.
	By() string
}

// Tokens of messages, counted where the counter has the model's tokenizer, otherwise estimated, each picture at the image price and the
// reasoning they replay as Estimate takes it. Whether they were counted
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

// The messages a tokenizer counts when the reasoning they replay is priced apart, as replayed gives it, aligned with them: the newest reply
// without its reasoning, which a chat template renders with it. The messages themselves when replayed is of another length, or no reply
// carries reasoning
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

// Size of the context the messages make as Tokens gives it, the messages since the anchor's count counted as Count counts them, replayed
// aligned with all the messages given. Whether the anchor still holds for them, and whether any of it is estimated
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
