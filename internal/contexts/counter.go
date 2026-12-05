package contexts

import (
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Counter counts tokens for the session's model with the model's own tokenizer, when the tokenizers host provides a tokenizer for the
// route. Each count reports whether the tokenizer made it or it is this package's estimate.
type Counter interface {
	// Tokens of a text as the model reads it inside a message
	Text(text string) (int, bool)
	// Tokens of messages as the provider is sent them, the framing of the model's chat format with them
	Messages(messages []*sessionsv1.Message) (int, bool)
	// Tokens of a whole request: the system prompt, the messages and the tool definitions
	Request(system string, messages []*sessionsv1.Message, definitions []map[string]any) (int, bool)
	// By returns the tokenizer that counts for the model, such as a Hugging Face repository (owner/name) or a tiktoken encoding. It is
	// empty while its counts are estimated.
	By() string
}

// Tokens of messages, counted where the counter has the model's tokenizer, otherwise estimated. Whether they were counted
func Count(counter Counter, messages []*sessionsv1.Message) (int, bool) {
	if counter != nil {
		if n, exact := counter.Messages(messages); exact {
			return n, true
		}
	}
	return Estimate(messages), false
}

// Size of the context the messages make as Tokens gives it, the messages since the anchor's count counted with the model's tokenizer
// where the counter has it. Whether the anchor still holds for them, and whether any of it is estimated
func (a *Anchor) Counted(messages []*sessionsv1.Message, counter Counter) (int, bool, bool) {
	if !a.matches(messages) {
		return 0, false, false
	}
	delta := messages[a.Count:]
	if len(delta) > 0 && delta[0].GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
		delta = delta[1:]
	}
	if len(delta) == 0 {
		return a.Prompt + a.Completion, true, false
	}
	n, exact := Count(counter, delta)
	return a.Prompt + a.Completion + n, true, !exact
}
