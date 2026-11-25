package approvals

import (
	"context"
	"strings"
)

// Something a person asked for that a guard warns of, which they affirm before it takes effect, such as a model they picked that costs
// far more than most
type Affirmation struct {
	// Heading of the prompt, such as Expensive model
	Title string
	// What takes effect once affirmed, as the prompt shows it, such as /model gpt-6-astra
	Subject string
	// What the guard says of it, whole sentences
	Detail string
	// Name of what is affirmed, the same each time it is asked, so the same question waiting already is answered once
	Key string
	// Words of the answer that goes ahead and has the guard stop asking, empty where none can be given
	Lasting string
}

// Asks the person of the session to affirm what they asked for, where they asked: in the window of the terminal app or the chat the session
// is shown in, the asker waiting for the answer. The answer is Once, Always (offered where the affirmation names a lasting answer) or
// Deny, a prompt that ran out of time counting as Deny; false, nothing asked, where nobody can be asked: a one-shot run, a scheduled job,
// a surface nobody answers
func (a *Approvals) Affirm(ctx context.Context, c Context, q Affirmation) (string, bool) {
	if c.Answer != nil || !a.present(c) {
		return "", false
	}
	choices := []Choice{{Once, "Go ahead"}}
	if strings.TrimSpace(q.Lasting) != "" {
		choices = append(choices, Choice{Always, q.Lasting})
	}
	choices = append(choices, Choice{Deny, "Keep what I had"})
	p := Prompt{Title: q.Title, Command: q.Subject, Description: q.Detail, Keys: []string{"affirm:" + q.Key}, Choices: choices, quiet: true}
	out := a.answered(ctx, c, p)
	switch out.choice {
	case Once, Always:
		return out.choice, true
	}
	return Deny, true
}

// Whether a person can be asked in the session of the context: no one-shot run, no scheduled job, no surface nobody answers, nobody
// answering in their place
func (a *Approvals) Answerable(c Context) bool {
	return c.Answer == nil && a.present(c)
}
